// Package netserve serves the wire API and the web UI on TCP, for access over the network and for the browser login
// of the web command.
//
// [Listen] binds a TCP address and prepares a [Server]; [Server.Serve] serves until its context ends. A listener is a
// token listener (docs/api.md section 3.2): nothing works without a credential, and the service's authorizer decides
// what each credential may do. In front of the API the server enforces, in this order:
//
//   - an allow list of client networks, checked when a connection is accepted and again per request;
//   - limits on connections, overall and per client (an IPv4 address or an IPv6 /64);
//   - TLS 1.3 with the post-quantum hybrid key exchange X25519MLKEM768 preferred, on by default unless the address is
//     loopback, with a configured certificate or a generated self-signed one whose pin it reports;
//   - the Host header against the names the server answers to (against DNS rebinding);
//   - authentication: tokens (bearer, Wisp-Token, or the WebSocket credential), basic auth against a password file or
//     with a token as the password, a verified client certificate, or the login credential of the web command;
//   - a backoff per client after failed passwords and tokens, checked before any hash, and bounds on how many
//     hashes run at once, overall and per client.
//
// The web UI's static files (Config.UI) carry no secrets and are served without a credential, because a browser
// cannot add its login header to a page load; on listeners that offer basic auth they ask for it, so the browser's
// own login dialog appears.
//
// What an authenticated request may do is not decided here. The server describes it as an [Identity] and turns it
// into the request's api.Principal through Config.Principal, the hook an authorizer with tokens and roles fills; the
// default, [DefaultPrincipal], passes only the presented tokens on.
package netserve

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi"
)

// TLSMode says whether a listener uses TLS.
type TLSMode int

// TLS modes.
const (
	// TLSAuto, the zero value, uses TLS unless the listen address is a loopback address.
	TLSAuto TLSMode = iota
	// TLSOn always uses TLS.
	TLSOn
	// TLSOff serves plain HTTP. On other than loopback addresses anyone on the network can then read credentials and
	// screens; the server logs a warning at start.
	TLSOff
)

// Auth configures how requests authenticate. Tokens (Authorization: Bearer, Wisp-Token headers, and the WebSocket
// credential of browsers) and the login credentials of [Server.WriteLoginFile] are always accepted; a verified client
// certificate counts when Config.ClientAuth verifies one.
type Auth struct {
	// Passwords checks basic-auth user names and passwords against a password file; nil turns it off.
	Passwords *Passwords
	// BasicTokens accepts a token as the basic-auth password, so a browser's own login dialog and curl -u work with
	// tokens. The user name is ignored, unless it names a user of Passwords, whose password it must then be.
	BasicTokens bool
	// Disabled lets requests without any credential through, as anonymous identities. The principal hook then
	// decides alone what they may do; the server logs a warning at start.
	Disabled bool
}

// basic reports whether basic auth is offered, so 401 answers ask browsers for it.
func (a Auth) basic() bool { return a.Passwords != nil || a.BasicTokens }

// Identity is what the server established about a request before the API sees it. At most one of User, Login, and
// ClientCert is set for most requests, but a request may carry several credentials.
type Identity struct {
	// Addr is the client's address.
	Addr netip.Addr
	// User is the basic-auth user name that matched the password file.
	User string
	// Login names the browser login (from the web command) whose credential the request presented. It is not a
	// secret. The credential itself is not among Tokens.
	Login string
	// ClientCert is the client certificate TLS verified against Config.ClientCAs.
	ClientCert *x509.Certificate
	// Tokens are the tokens the request presented. The authorizer checks them; TokensVerified says whether
	// Config.TokenCheck found one of them valid.
	Tokens         []string
	TokensVerified bool
	// Anonymous is set for requests served without a credential: discovery and, without basic auth, the UI's static
	// files, which are served to everyone, and requests that Auth.Disabled let through. Alone it grants nothing.
	Anonymous bool
	// AuthDisabled is set, with Anonymous, when Auth.Disabled let a request without a credential through: the
	// operator turned authentication off, so the principal hook decides what such a request may do.
	AuthDisabled bool
}

// PrincipalFunc turns the identity of a request into its principal. An *api.Error it returns answers the request.
type PrincipalFunc func(r *http.Request, id Identity) (api.Principal, error)

// DefaultPrincipal is the principal of an identity without an authorizer that knows users or logins: a remote
// principal with the presented tokens, or, for an anonymous identity that Auth.Disabled did not let through
// (discovery, the UI's static files), an anonymous principal without tokens. The ID names the strongest credential
// for logs, never a secret.
func DefaultPrincipal(id Identity) api.Principal {
	desc := id.Addr.String()
	switch {
	case id.User != "":
		desc = "user:" + id.User
	case id.Login != "":
		desc = "login:" + id.Login
	case id.ClientCert != nil:
		desc = "cert:" + id.ClientCert.Subject.CommonName
	case id.Anonymous && !id.AuthDisabled:
		// Served without a credential (discovery, the UI's static files): allowed only what is public.
		return api.Principal{Kind: api.PrincipalAnonymous, ID: desc}
	}
	return api.Principal{Kind: api.PrincipalRemote, ID: desc, Tokens: id.Tokens}
}

// Config configures a network listener.
type Config struct {
	// Addr is the TCP address, such as "0.0.0.0:8443", "[::]:8443", or "127.0.0.1:0" for any free port.
	Addr string
	// TLS selects TLS; see [TLSMode].
	TLS TLSMode
	// CertFile and KeyFile name a PEM certificate chain and key (ECDSA, Ed25519, or RSA). They are reloaded when they
	// change. Without them the server generates an ECDSA P-256 key and a self-signed certificate in StateDir.
	CertFile, KeyFile string
	// StateDir holds the generated key and certificate (CertFileName and KeyFileName, mode 0600). The key is kept
	// across restarts, so the pin stays the same.
	StateDir string
	// Names are DNS names and IP addresses the server answers to besides localhost, the loopback addresses, the
	// machine's host name, and the bound address. They go into a generated certificate and the allowed hosts.
	Names []string
	// ClientAuth and ClientCAs request client certificates. A certificate verified against ClientCAs authenticates
	// a request (Identity.ClientCert).
	ClientAuth tls.ClientAuthType
	ClientCAs  *x509.CertPool
	// AllowedHosts lists the Host header values (without port) the server answers. A leading "*." matches any
	// subdomain, and "*" any host. Nil allows Names, the certificate's names, and the addresses of the machine.
	AllowedHosts []string
	// AllowedOrigins lists browser origins ("https://example.com") allowed besides the server's own.
	AllowedOrigins []string
	// Auth configures authentication.
	Auth Auth
	// Allow lists the client networks served; empty allows every address.
	Allow []netip.Prefix
	// MaxConns and MaxConnsPerClient bound open connections overall and per client; zero means 128 and 32.
	MaxConns, MaxConnsPerClient int
	// MaxHashes bounds the password hashes checked at once; zero means 4.
	MaxHashes int
	// Service is the service the API serves; required.
	Service wisp.Service
	// API configures the API handler. Listener, Principal, AllowedHosts, AllowedOrigins, and a missing Logger are
	// set by the server.
	API httpapi.Options
	// UI, when set, serves every path outside /v1, such as the web UI. A page load cannot carry the credential the
	// UI keeps in session storage, so without basic auth (Auth.Passwords or Auth.BasicTokens) the UI is served to
	// every client the network rules let through, with an identity that only has Addr and Anonymous set; it must
	// serve nothing secret and grant no authority from such requests. With basic auth it is served only to requests
	// with a credential the server checked (a password, a login, a client certificate, or tokens TokenCheck
	// accepted), so the browser's own login dialog appears, unless Auth.Disabled lets credential-less requests through.
	UI http.Handler
	// Principal builds the principal of an authenticated request; nil uses [DefaultPrincipal].
	Principal PrincipalFunc
	// TokenCheck reports whether at least one of the presented tokens is valid. It must know every token a
	// client may present: the daemon token and the tokens of locked sessions and groups. With it, a request whose
	// tokens are all invalid is refused before the API and counts toward the backoff, and checked tokens open the
	// UI. It runs under the same per-client and overall bounds as password hashes, and only for requests without
	// another checked credential. Without it, tokens pass to the API unchecked, where the authorizer decides; they
	// do not open the UI, and each 401 the API answers to them counts toward the backoff.
	TokenCheck func(ctx context.Context, tokens []string) (bool, error)
	// LoginCodeTTL is how long a login code stays valid; zero means DefaultLoginCodeTTL. LoginTTL is how long a
	// browser login lasts; zero means DefaultLoginTTL.
	LoginCodeTTL, LoginTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Server is a bound network listener. Create it with [Listen] and run it with [Server.Serve].
type Server struct {
	cfg      Config
	log      *slog.Logger
	ln       net.Listener
	addr     netip.AddrPort
	loopback bool
	secure   bool
	certs    *certSource
	api      *httpapi.Handler
	http     *http.Server
	hosts    []string
	logins   logins
	backoff  backoff
	hashes   chan struct{}
	slotsMu  sync.Mutex
	slots    map[netip.Addr]*clientSlot
}

// Listen binds cfg.Addr and prepares the TLS certificate, without serving yet.
func Listen(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Service == nil {
		return nil, errors.New("netserve: Config.Service is required")
	}
	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return nil, errors.New("netserve: set both CertFile and KeyFile, or neither")
	}
	if cfg.ClientAuth >= tls.VerifyClientCertIfGiven && cfg.ClientCAs == nil {
		return nil, errors.New("netserve: verifying client certificates needs ClientCAs")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = 128
	}
	if cfg.MaxConnsPerClient <= 0 {
		cfg.MaxConnsPerClient = 32
	}
	if cfg.MaxHashes <= 0 {
		cfg.MaxHashes = 4
	}
	if cfg.LoginCodeTTL <= 0 {
		cfg.LoginCodeTTL = DefaultLoginCodeTTL
	}
	if cfg.LoginTTL <= 0 {
		cfg.LoginTTL = DefaultLoginTTL
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Server{
		cfg:     cfg,
		log:     log,
		logins:  logins{now: cfg.Now, codeTTL: cfg.LoginCodeTTL, ttl: cfg.LoginTTL},
		backoff: backoff{now: cfg.Now},
		hashes:  make(chan struct{}, cfg.MaxHashes),
		slots:   map[netip.Addr]*clientSlot{},
	}

	raw, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("netserve: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			raw.Close()
		}
	}()
	s.addr = raw.Addr().(*net.TCPAddr).AddrPort()
	s.addr = netip.AddrPortFrom(s.addr.Addr().Unmap(), s.addr.Port())
	s.loopback = s.addr.Addr().IsLoopback()
	switch cfg.TLS {
	case TLSAuto:
		s.secure = !s.loopback
	case TLSOn:
		s.secure = true
	case TLSOff:
		if !s.loopback {
			log.Warn("serving plain HTTP on the network: anyone on the path can read credentials and screens",
				"addr", s.addr.String())
		}
	default:
		return nil, fmt.Errorf("netserve: unknown TLS mode %d", cfg.TLS)
	}
	if cfg.Auth.Disabled {
		log.Warn("authentication is off: anyone who reaches the listener gets what anonymous requests may do",
			"addr", s.addr.String())
	}

	names := s.names()
	var ln net.Listener = &limitListener{Listener: raw, allow: cfg.Allow, max: cfg.MaxConns,
		perIP: cfg.MaxConnsPerClient, log: log}
	if s.secure {
		certFile, keyFile := cfg.CertFile, cfg.KeyFile
		if certFile == "" {
			if certFile, keyFile, err = ensureCert(cfg.StateDir, names, cfg.Now(), log); err != nil {
				return nil, err
			}
		}
		if s.certs, err = newCertSource(certFile, keyFile, cfg.Now, log); err != nil {
			return nil, err
		}
		ln = tls.NewListener(ln, serverTLS(s.certs.get, cfg.ClientAuth, cfg.ClientCAs))
	}
	s.ln = ln
	s.hosts = cfg.AllowedHosts
	if s.hosts == nil {
		s.hosts = s.defaultHosts(names)
	}

	o := cfg.API
	o.Listener = api.ListenerToken
	o.Principal = s.principal
	o.AllowedHosts = []string{"*"} // checked here, with wildcard names
	o.AllowedOrigins = cfg.AllowedOrigins
	if o.Logger == nil {
		o.Logger = log
	}
	s.api = httpapi.New(cfg.Service, o)
	s.http = httpapi.NewServer(s, log)
	if s.secure {
		log.Info("listening with TLS", "addr", s.addr.String(), "pin", s.Pin())
	} else {
		log.Info("listening", "addr", s.addr.String())
	}
	ok = true
	return s, nil
}

// names returns the names a generated certificate covers.
func (s *Server) names() []string {
	names := []string{"localhost", "127.0.0.1", "::1"}
	if h, err := os.Hostname(); err == nil && h != "" {
		names = append(names, h)
	}
	if a := s.addr.Addr(); !a.IsUnspecified() {
		names = append(names, a.String())
	}
	for _, n := range s.cfg.Names {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// defaultHosts allows the certificate's names, Config.Names, and, on an unspecified address, every address of the
// machine.
func (s *Server) defaultHosts(names []string) []string {
	hosts := slices.Clone(names)
	if s.certs != nil {
		leaf := s.certs.leaf()
		hosts = append(hosts, leaf.DNSNames...)
		for _, ip := range leaf.IPAddresses {
			hosts = append(hosts, ip.String())
		}
	}
	if s.addr.Addr().IsUnspecified() {
		if addrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range addrs {
				if pn, ok := a.(*net.IPNet); ok {
					hosts = append(hosts, pn.IP.String())
				}
			}
		}
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// Addr returns the bound address.
func (s *Server) Addr() netip.AddrPort { return s.addr }

// URL returns the server's base URL with the literal bound address, such as https://192.0.2.1:8443; on an
// unspecified address it uses the loopback address.
func (s *Server) URL() string {
	a := s.addr.Addr()
	if a.IsUnspecified() {
		a = netip.MustParseAddr("127.0.0.1")
		if s.addr.Addr().Is6() {
			a = netip.IPv6Loopback()
		}
	}
	scheme := "http"
	if s.secure {
		scheme = "https"
	}
	return scheme + "://" + netip.AddrPortFrom(a, s.addr.Port()).String()
}

// Pin returns the pin of the certificate served (see [Pin]), or "" without TLS.
func (s *Server) Pin() string {
	if s.certs == nil {
		return ""
	}
	return Pin(s.certs.leaf())
}

// Secure reports whether the server uses TLS.
func (s *Server) Secure() bool { return s.secure }

// IssueLogin returns a single-use login code for a browser, valid for Config.LoginCodeTTL. Posting it to LoginPath
// as the form field "code" logs the browser in: the answer leaves a login credential (starting with LoginPrefix) in
// the tab's session storage under LoginStorageKey, and the web UI presents it like a token, as a bearer token or the
// WebSocket credential. Hand the code out only to the server's own user, never in a URL or a command line;
// [Server.WriteLoginFile] does that.
func (s *Server) IssueLogin() (code string, expires time.Time, err error) {
	return s.logins.issue()
}

// WriteLoginFile issues a login code and writes a page into dir (a private directory, such as the runtime
// directory) that posts it to the server at once. Opening the file in a browser logs the browser in. The file is
// mode 0600; the caller removes it once the browser has opened it.
//
// The login lives in the tab's session storage, which browsers keep per tab and per scheme, host, and port, and
// travels only as a header the web UI adds. No cookie is set, so a server another user runs on another port of the
// same host never receives it. A login ends when it expires, on logout, or when the listener closes.
func (s *Server) WriteLoginFile(dir string) (string, error) {
	code, _, err := s.logins.issue()
	if err != nil {
		return "", err
	}
	return writeLoginFile(dir, s.URL()+LoginPath, code)
}

// Serve serves connections until ctx ends, then ends the streams and waits up to five seconds for requests to
// finish. It returns nil after a shutdown that ctx asked for.
func (s *Server) Serve(ctx context.Context) error {
	errc := make(chan error, 1)
	go func() { errc <- s.http.Serve(s.ln) }()
	select {
	case err := <-errc:
		return fmt.Errorf("netserve: %w", err)
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.api.Shutdown(sctx)
	if err := s.http.Shutdown(sctx); err != nil {
		_ = s.http.Close()
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("netserve: %w", err)
	}
	return nil
}

// Close closes the listener without serving; use it when Serve never runs.
func (s *Server) Close() error { return s.ln.Close() }

type identityKey struct{}

// principal is the API's principal hook: it reads the identity ServeHTTP stored.
func (s *Server) principal(r *http.Request) (api.Principal, error) {
	id, ok := r.Context().Value(identityKey{}).(Identity)
	if !ok {
		return api.Principal{}, api.Errorf(api.CodeInternal, "the request has no identity")
	}
	if s.cfg.Principal != nil {
		return s.cfg.Principal(r, id)
	}
	return DefaultPrincipal(id), nil
}

// ServeHTTP checks the client, the Host header, and the credentials, and dispatches the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip := remoteAddr(r.RemoteAddr)
	if !allowed(s.cfg.Allow, ip) {
		s.refuse(w, r, api.Errorf(api.CodeForbidden, "this address is not served"))
		return
	}
	if !hostAllowed(s.hosts, r.Host) {
		s.refuse(w, r, api.Errorf(api.CodeForbidden, "the host %q is not served here", r.Host))
		return
	}
	switch r.URL.Path {
	case LoginPath:
		s.serveLogin(w, r)
		return
	case LogoutPath:
		s.serveLogout(w, r)
		return
	case "/v1":
		// Discovery is served to everyone. Passwords are not checked here, so it is no oracle for guessing them.
		r2 := stripBasic(r)
		tokens, _ := httpapi.RequestTokens(r2)
		tokens, _, _ = s.logins.takeLogins(tokens)
		s.api.ServeHTTP(w, withIdentity(r2, Identity{Addr: ip, Tokens: tokens, Anonymous: true}))
		return
	}
	isAPI := r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") || s.cfg.UI == nil
	if !isAPI && !s.cfg.Auth.basic() {
		s.cfg.UI.ServeHTTP(w, withIdentity(r, Identity{Addr: ip, Anonymous: true}))
		return
	}
	if d := s.backoff.wait(ip); d > 0 && hasCredential(r) {
		s.tooMany(w, r, d)
		return
	}
	id, r2, res := s.authenticate(r, ip)
	if res.backedOff {
		s.tooMany(w, r, s.backoff.wait(ip))
		return
	}
	if res.bad && !res.counted {
		s.backoff.fail(ip)
	}
	switch {
	case id.verified():
	case s.cfg.Auth.Disabled && !res.bad:
		id.Anonymous, id.AuthDisabled = true, true
	case isAPI && len(id.Tokens) > 0 && s.cfg.TokenCheck == nil:
		// The authorizer checks the tokens; its 401 counts as a failure below.
	default:
		s.refuse(w, r, api.Errorf(api.CodeUnauthorized, "no valid credential"))
		return
	}
	uncheckedTokens := !id.verified() && len(id.Tokens) > 0
	sw := &statusWriter{ResponseWriter: w, onStatus: func(code int) {
		if code != http.StatusUnauthorized {
			return
		}
		if s.cfg.Auth.basic() {
			w.Header().Set("WWW-Authenticate", `Basic realm="wisp", charset="UTF-8"`)
		}
		if uncheckedTokens {
			s.backoff.fail(ip) // a 401 comes only from the authorizer, so it cannot be provoked otherwise
		}
	}}
	r2 = withIdentity(r2, id)
	if isAPI {
		s.api.ServeHTTP(sw, r2)
		return
	}
	s.cfg.UI.ServeHTTP(sw, r2)
}

// verified reports whether the server itself checked one of the identity's credentials.
func (id Identity) verified() bool {
	return id.User != "" || id.Login != "" || id.ClientCert != nil || id.TokensVerified
}

func withIdentity(r *http.Request, id Identity) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), identityKey{}, id))
}

// authResult says what authenticate found besides the identity.
type authResult struct {
	bad       bool // a password, token, or basic header was wrong
	backedOff bool // the client went into backoff while it waited for its turn to check a hash
	counted   bool // the failure is already recorded
}

// authenticate checks the request's credentials. It returns the identity and the request the API sees (without
// basic credentials; a token given as the basic password becomes the bearer token).
func (s *Server) authenticate(r *http.Request, ip netip.Addr) (Identity, *http.Request, authResult) {
	id := Identity{Addr: ip}
	var res authResult
	slow := func(check func() (ok, failed bool)) bool {
		ok, backedOff, failed := s.slow(r.Context(), ip, check)
		res.backedOff = res.backedOff || backedOff
		res.counted = res.counted || failed
		return ok
	}
	passwordCheck := func(check func() bool) bool {
		return slow(func() (bool, bool) { ok := check(); return ok, !ok })
	}
	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.VerifiedChains[0]) > 0 {
		id.ClientCert = r.TLS.VerifiedChains[0][0]
	}
	r2 := r
	if scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Basic") {
		user, pw, ok := r.BasicAuth()
		r2 = stripBasic(r)
		switch {
		case !ok:
			res.bad = true
		case s.cfg.Auth.Passwords != nil:
			match, known, err := s.cfg.Auth.Passwords.verify(user, pw, !s.cfg.Auth.BasicTokens, passwordCheck)
			if err != nil {
				s.log.Warn("the password file changed and does not load", "err", err)
			}
			switch {
			case match:
				id.User = user
			case res.backedOff:
			case !known && s.cfg.Auth.BasicTokens:
				r2.Header.Set("Authorization", "Bearer "+pw)
			default:
				res.bad = true
				s.log.Info("refused basic auth", "addr", r.RemoteAddr)
			}
		case s.cfg.Auth.BasicTokens:
			r2.Header.Set("Authorization", "Bearer "+pw)
		default:
			res.bad = true
		}
	}
	tokens, err := httpapi.RequestTokens(r2)
	if err != nil {
		res.bad = true
		return id, r2, res
	}
	// Login credentials carry 256 random bits, so a stale one (from before a restart) is not counted as a guess.
	id.Tokens, id.Login, _ = s.logins.takeLogins(tokens)
	tokens = id.Tokens
	// Tokens next to another checked credential go to the authorizer unchecked: one of them may be stale without
	// making the request a guess.
	if len(tokens) > 0 && s.cfg.TokenCheck != nil && !res.backedOff && !id.verified() {
		var cerr error
		id.TokensVerified = slow(func() (bool, bool) {
			ok, err := s.cfg.TokenCheck(r.Context(), tokens)
			cerr = err
			return ok && err == nil, err == nil && !ok
		})
		if cerr != nil {
			s.log.Warn("checking tokens failed", "err", cerr)
		} else if !id.TokensVerified && !res.backedOff {
			res.bad = true
		}
	}
	return id, r2, res
}

// slow runs a password or token check: one at a time per client and at most Config.MaxHashes overall, so one
// client cannot occupy every slot. A client that went into backoff while it waited is not checked (backedOff). A
// failed check is recorded before the client's next check may start.
func (s *Server) slow(ctx context.Context, ip netip.Addr, check func() (ok, failed bool)) (ok, backedOff, failed bool) {
	key := clientKey(ip)
	s.slotsMu.Lock()
	slot := s.slots[key]
	if slot == nil {
		slot = &clientSlot{turn: make(chan struct{}, 1)}
		s.slots[key] = slot
	}
	slot.refs++
	s.slotsMu.Unlock()
	defer func() {
		s.slotsMu.Lock()
		if slot.refs--; slot.refs == 0 {
			delete(s.slots, key)
		}
		s.slotsMu.Unlock()
	}()
	select {
	case slot.turn <- struct{}{}:
	case <-ctx.Done():
		return false, false, false
	}
	defer func() { <-slot.turn }()
	if s.backoff.wait(ip) > 0 {
		return false, true, false
	}
	select {
	case s.hashes <- struct{}{}:
	case <-ctx.Done():
		return false, false, false
	}
	ok, failed = check()
	<-s.hashes
	if failed {
		s.backoff.fail(ip)
	}
	return ok, false, failed
}

// clientSlot lines up the slow checks of one client.
type clientSlot struct {
	turn chan struct{}
	refs int
}

// stripBasic returns a copy of the request without basic credentials, which the API does not accept.
func stripBasic(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	if scheme, _, _ := strings.Cut(r2.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "Basic") {
		r2.Header.Del("Authorization")
	}
	return r2
}

// hasCredential reports whether the request presents a password or token, the credentials that can be guessed.
func hasCredential(r *http.Request) bool {
	return r.Header.Get("Authorization") != "" || len(r.Header.Values("Wisp-Token")) > 0 ||
		strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "auth.")
}

// refuse answers a request the server does not pass on: with the API's error body on API paths, plain text
// elsewhere, and a basic-auth challenge for browsers when basic auth is offered.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, e *api.Error) {
	noStore(w)
	if e.Code == api.CodeUnauthorized && s.cfg.Auth.basic() {
		w.Header().Set("WWW-Authenticate", `Basic realm="wisp", charset="UTF-8"`)
	}
	if e.Class == "" {
		e.Class = e.Code.Class()
	}
	if r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/") {
		data, err := api.Encode(api.ErrorBody{Error: e})
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(e.HTTPStatus())
			_, _ = w.Write(data)
			return
		}
	}
	http.Error(w, e.Message, e.HTTPStatus())
}

// hostAllowed checks a Host header against the allowed names.
func hostAllowed(hosts []string, host string) bool {
	name := host
	if hn, _, err := net.SplitHostPort(host); err == nil {
		name = hn
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	if name == "" {
		return false
	}
	for _, a := range hosts {
		switch {
		case a == "*", strings.EqualFold(a, name):
			return true
		case strings.HasPrefix(a, "*."):
			if len(name) > len(a)-1 && strings.EqualFold(name[len(name)-len(a)+1:], a[1:]) {
				return true
			}
		}
	}
	return false
}

// originAllowed reports whether a browser request comes from the server's own origin or an allowed one; requests
// without an Origin header are not from a browser page and pass.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	want := "http://" + r.Host
	if s.secure {
		want = "https://" + r.Host
	}
	if strings.EqualFold(origin, want) {
		return true
	}
	for _, a := range s.cfg.AllowedOrigins {
		if strings.EqualFold(strings.TrimSuffix(a, "/"), origin) {
			return true
		}
	}
	return false
}

// statusWriter reports the status of an answer once. It passes Flush and Hijack through for streams.
type statusWriter struct {
	http.ResponseWriter
	onStatus func(int)
	done     bool
}

func (w *statusWriter) report(code int) {
	if !w.done {
		w.done = true
		w.onStatus(code)
	}
}

func (w *statusWriter) WriteHeader(code int) {
	w.report(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.report(http.StatusOK)
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection's writer.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	w.report(http.StatusOK)
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.report(http.StatusSwitchingProtocols)
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
