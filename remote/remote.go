// Package remote keeps named remote servers and turns references to them into client targets.
//
// A [Store] is a TOML file in the user's configuration directory (see [DefaultPath]) with one table per remote:
//
//	[remote.work]
//	url = "https://work.example:8443"
//	pin = "sha256:9f86d0..."
//	token_file = "work.token"
//
// The file holds no secrets: a remote names where its token comes from, a file (mode 0600 on Unix; a relative
// path is relative to the store's directory) or an environment variable, never the token itself.
//
// [Store.Target] resolves "@name" and "name:" references, and https URLs, which pick up the pin of a stored remote
// with the same URL. A server's key becomes trusted only explicitly: [Trust] fetches the key of a new server and
// accepts it when it matches a pin given out of band, when a confirmation callback shows it to the user and they
// agree, or when the caller asked for trust on first use.
package remote

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
)

// FileName is the name of the store inside the application's configuration directory.
const FileName = "remotes.toml"

// Remote is one stored server.
type Remote struct {
	// URL is the server's base URL, https://host:port.
	URL string `toml:"url"`
	// Pin is the SHA-256 of the server's public key ("sha256:" and hex), as client.Target.Pin takes it. Empty means
	// the certificate is verified against the system's certificate authorities.
	Pin string `toml:"pin,omitempty"`
	// TokenFile names a file holding the token to present.
	TokenFile string `toml:"token_file,omitempty"`
	// TokenEnv names an environment variable holding the token to present.
	TokenEnv string `toml:"token_env,omitempty"`
}

// Check reports why r cannot be stored, or nil.
func (r Remote) Check() error {
	u, err := url.Parse(r.URL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("remote: the URL %q has no host", r.URL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return fmt.Errorf("remote: the URL %q must use https (plain http only for loopback addresses)", r.URL)
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("remote: the URL %q is a server's base, without path, query, or user", r.URL)
	}
	if r.Pin != "" {
		if _, err := NormalizePin(r.Pin); err != nil {
			return err
		}
	}
	if r.TokenFile != "" && r.TokenEnv != "" {
		return errors.New("remote: set token_file or token_env, not both")
	}
	return nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// NormalizePin returns a pin in the form "sha256:" plus lowercase hex. It accepts hex with or without colons and
// the "sha256:" prefix.
func NormalizePin(pin string) (string, error) {
	s := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(pin)), "sha256:")
	s = strings.ReplaceAll(s, ":", "")
	if len(s) != 64 || strings.Trim(s, "0123456789abcdef") != "" {
		return "", fmt.Errorf("remote: %q is not a pin (the hex SHA-256 of a server's public key)", pin)
	}
	return "sha256:" + s, nil
}

// file is the TOML layout of a store.
type file struct {
	Remote map[string]Remote `toml:"remote"`
}

// Store is a set of named remotes kept in a file. It is not safe for concurrent use.
type Store struct {
	path    string
	remotes map[string]Remote
	// Getenv reads environment variables for token_env; nil means os.Getenv.
	Getenv func(string) string
}

// DefaultPath returns the store's path for an application: FileName inside app's directory in the user's
// configuration directory ($XDG_CONFIG_HOME or ~/.config on Unix, ~/Library/Application Support on macOS,
// %AppData% on Windows).
func DefaultPath(app string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("remote: %w", err)
	}
	return filepath.Join(dir, app, FileName), nil
}

// Load reads the store at path. A missing file is an empty store, which [Store.Save] creates.
func Load(path string) (*Store, error) {
	s := &Store{path: path, remotes: map[string]Remote{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("remote: %w", err)
	}
	var f file
	md, err := toml.NewDecoder(bytes.NewReader(data)).Decode(&f)
	if err != nil {
		return nil, fmt.Errorf("remote: %s: %w", path, err)
	}
	if un := md.Undecoded(); len(un) > 0 {
		return nil, fmt.Errorf("remote: %s: unknown key %s", path, un[0])
	}
	for name, r := range f.Remote {
		if err := api.CheckName(name); err != nil {
			return nil, fmt.Errorf("remote: %s: the name %q %v", path, name, err)
		}
		if err := r.Check(); err != nil {
			return nil, fmt.Errorf("%w (remote %q in %s)", err, name, path)
		}
		if r.Pin != "" {
			r.Pin, _ = NormalizePin(r.Pin)
		}
		s.remotes[name] = r
	}
	return s, nil
}

// Path returns the file the store reads and writes.
func (s *Store) Path() string { return s.path }

// Names returns the stored names, sorted.
func (s *Store) Names() []string {
	names := make([]string, 0, len(s.remotes))
	for n := range s.remotes {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Get returns a stored remote.
func (s *Store) Get(name string) (Remote, bool) {
	r, ok := s.remotes[name]
	return r, ok
}

// Set adds or replaces a remote; [Store.Save] writes it.
func (s *Store) Set(name string, r Remote) error {
	if err := api.CheckName(name); err != nil {
		return fmt.Errorf("remote: the name %q %v", name, err)
	}
	if err := r.Check(); err != nil {
		return err
	}
	if r.Pin != "" {
		r.Pin, _ = NormalizePin(r.Pin)
	}
	s.remotes[name] = r
	return nil
}

// Remove deletes a remote and reports whether it existed; [Store.Save] writes the change.
func (s *Store) Remove(name string) bool {
	_, ok := s.remotes[name]
	delete(s.remotes, name)
	return ok
}

// Save writes the store with mode 0600 through a temporary file, creating its directory with mode 0700.
func (s *Store) Save() error {
	var buf bytes.Buffer
	buf.WriteString("# wisp remotes; tokens live in the files or variables named here, never in this file.\n")
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(file{Remote: s.remotes}); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	f, err := os.CreateTemp(dir, "."+FileName+".*")
	if err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return fmt.Errorf("remote: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("remote: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	return nil
}

// ParseRef returns the remote name of a reference: "@name" or "name:". URLs ("https://...") and other strings are
// not references.
func ParseRef(ref string) (string, bool) {
	if name, ok := strings.CutPrefix(ref, "@"); ok && name != "" {
		return name, true
	}
	if name, ok := strings.CutSuffix(ref, ":"); ok && name != "" && !strings.ContainsAny(name, ":/") {
		return name, true
	}
	return "", false
}

// Target returns the client target of a reference: a stored remote ("@name" or "name:"), or a server URL. A URL
// that a stored remote has takes that remote's pin and token; another https URL is verified against the system's
// certificate authorities, so an unknown self-signed server fails until it is trusted (see [Trust]).
func (s *Store) Target(ref string) (client.Target, error) {
	var r Remote
	if name, ok := ParseRef(ref); ok {
		var found bool
		if r, found = s.remotes[name]; !found {
			return client.Target{}, fmt.Errorf("remote: no remote named %q in %s", name, s.path)
		}
	} else {
		r = Remote{URL: ref}
		if err := r.Check(); err != nil {
			return client.Target{}, err
		}
		for _, name := range s.Names() {
			if sameURL(s.remotes[name].URL, ref) {
				r = s.remotes[name]
				break
			}
		}
	}
	t := client.Target{URL: strings.TrimSuffix(r.URL, "/"), Pin: r.Pin}
	tok, err := s.token(r)
	if err != nil {
		return client.Target{}, err
	}
	if tok != "" {
		t.Tokens = []string{tok}
	}
	return t, nil
}

func sameURL(a, b string) bool {
	ua, err1 := url.Parse(a)
	ub, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// maxTokenFile bounds a token file; a token is at most 512 bytes.
const maxTokenFile = 4096

func (s *Store) token(r Remote) (string, error) {
	switch {
	case r.TokenEnv != "":
		getenv := s.Getenv
		if getenv == nil {
			getenv = os.Getenv
		}
		tok := strings.TrimSpace(getenv(r.TokenEnv))
		if tok == "" {
			return "", fmt.Errorf("remote: the variable %s that should hold the token is empty", r.TokenEnv)
		}
		return tok, api.CheckToken(tok)
	case r.TokenFile != "":
		path := r.TokenFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(filepath.Dir(s.path), path)
		}
		if err := checkPrivate(path); err != nil {
			return "", err
		}
		data, err := readSmall(path, maxTokenFile)
		if err != nil {
			return "", err
		}
		if len(data) > maxTokenFile {
			return "", fmt.Errorf("remote: the token file %s is too large", path)
		}
		tok := strings.TrimSpace(string(data))
		if err := api.CheckToken(tok); err != nil {
			return "", fmt.Errorf("remote: the token in %s: %w", path, err)
		}
		return tok, nil
	}
	return "", nil
}

// readSmall reads up to limit+1 bytes of a regular file, so a device or a pipe in its place cannot make it hang.
func readSmall(path string, limit int64) ([]byte, error) {
	if fi, err := os.Stat(path); err == nil && !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("remote: the token file %s is not a regular file", path) // opening a pipe would block
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("remote: reading the token: %w", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("remote: the token file %s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, fmt.Errorf("remote: reading the token: %w", err)
	}
	return data, nil
}

// Dial resolves a reference through the store and connects; base supplies the settings a reference does not
// carry, such as the logger or a TLS configuration.
func (s *Store) Dial(ctx context.Context, ref string, base client.Target) (*client.Client, error) {
	t, err := s.Target(ref)
	if err != nil {
		return nil, err
	}
	t.TLS, t.Logger = base.TLS, base.Logger
	t.Tokens = append(t.Tokens, base.Tokens...)
	return client.Dial(ctx, t)
}

// Peer describes a server's certificate as [Probe] saw it.
type Peer struct {
	// Pin is the pin of the server's key.
	Pin string
	// Subject, DNSNames, IPs, and NotAfter describe the certificate, for showing to a user.
	Subject  string
	DNSNames []string
	IPs      []string
	NotAfter time.Time
	// Verified reports whether the certificate chain verified against the system's certificate authorities for the
	// URL's host.
	Verified bool
}

// Probe connects to an https server and returns its certificate's pin and description, without trusting it.
func Probe(ctx context.Context, rawURL string, base *tls.Config) (Peer, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return Peer{}, fmt.Errorf("remote: probing needs an https URL, not %q", rawURL)
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	cfg := &tls.Config{}
	if base != nil {
		cfg = base.Clone()
	}
	cfg.MinVersion = tls.VersionTLS13
	cfg.InsecureSkipVerify = true // the key is only reported here; trusting it is the caller's decision
	cfg.VerifyConnection = nil
	cfg.ServerName = u.Hostname()
	d := tls.Dialer{Config: cfg, NetDialer: &net.Dialer{Timeout: 10 * time.Second}}
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return Peer{}, fmt.Errorf("remote: %w", err)
	}
	defer conn.Close()
	cs := conn.(*tls.Conn).ConnectionState()
	if len(cs.PeerCertificates) == 0 {
		return Peer{}, errors.New("remote: the server sent no certificate")
	}
	leaf := cs.PeerCertificates[0]
	p := Peer{Pin: client.PinOf(leaf), Subject: leaf.Subject.String(), DNSNames: leaf.DNSNames, NotAfter: leaf.NotAfter}
	for _, ip := range leaf.IPAddresses {
		p.IPs = append(p.IPs, ip.String())
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	opts := x509.VerifyOptions{DNSName: u.Hostname(), Intermediates: inter}
	if base != nil && base.RootCAs != nil {
		opts.Roots = base.RootCAs
	}
	_, verr := leaf.Verify(opts)
	p.Verified = verr == nil
	return p, nil
}

// TrustOptions say how [Trust] decides about a server's key.
type TrustOptions struct {
	// Pin is a pin the user got out of band, such as from the server's log. The server's key must match it.
	Pin string
	// Confirm shows a new key to the user and returns whether they trust it.
	Confirm func(Peer) (bool, error)
	// FirstUse trusts whatever key the server presents now. Use it only when the user asked for it: it trusts an
	// attacker who is in the path at this moment.
	FirstUse bool
	// TLS is the base TLS configuration for the probe, for example with other root certificates.
	TLS *tls.Config
}

// Errors of [Trust], for errors.Is.
var (
	// ErrUntrusted says that nothing established trust in the server's key.
	ErrUntrusted = errors.New("remote: the server's key is not trusted")
	// ErrPinMismatch says that the server's key does not match the expected pin.
	ErrPinMismatch = errors.New("remote: the server's key does not match the pin")
)

// Trust decides whether to trust the key of the server at rawURL and returns the pin to store. A key must match
// o.Pin when it is set. Otherwise a certificate that verifies against the certificate authorities needs no pin
// (Trust returns ""), and another key is trusted when o.Confirm agrees or with o.FirstUse. Without any of these it
// fails with ErrUntrusted and an error that names the key's pin, so the user can compare it with the server's. A
// plain http URL (loopback only) has no key and needs no trust.
func Trust(ctx context.Context, rawURL string, o TrustOptions) (string, error) {
	if err := (Remote{URL: rawURL}).Check(); err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.ToLower(rawURL), "http://") {
		if o.Pin != "" {
			return "", errors.New("remote: a pin needs an https URL")
		}
		return "", nil
	}
	peer, err := Probe(ctx, rawURL, o.TLS)
	if err != nil {
		return "", err
	}
	switch {
	case o.Pin != "":
		want, err := NormalizePin(o.Pin)
		if err != nil {
			return "", err
		}
		if want != peer.Pin {
			return "", fmt.Errorf("%w: the server presents %s, expected %s", ErrPinMismatch, peer.Pin, want)
		}
		return peer.Pin, nil
	case peer.Verified:
		return "", nil
	case o.Confirm != nil:
		ok, err := o.Confirm(peer)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: refused %s", ErrUntrusted, peer.Pin)
		}
		return peer.Pin, nil
	case o.FirstUse:
		return peer.Pin, nil
	}
	return "", fmt.Errorf("%w: it presents %s; compare it with the pin the server logged and pass it as the pin",
		ErrUntrusted, peer.Pin)
}
