// Package httpapi serves the wire API of docs/api.md (REST plus WebSocket streams) over any wisp.Service.
//
// [New] returns an http.Handler for one listener. Every request is checked before it reaches the service: the Host
// header against the allowed hosts (a defense against DNS rebinding), the Origin header against the request's own
// origin and the allowed origins, request bodies and query strings strictly against the api types, and body sizes
// against the limits. The handler then builds the request's principal from the listener kind, the peer of a local
// connection (see package local), and the presented tokens, and calls the service scoped to that principal through
// wisp.Scoper, so the service's Authorizer decides every operation. Failures answer with the error body and the one
// HTTP status of their class.
//
// Streams open over WebSockets with the subprotocol wisp.v1, or over a host's own byte pipe through
// [Handler.ServePipe]. Optional operations that wisp.Service does not cover are served when the service implements
// their interface: shutdown (wisp.Shutdowner), session upgrades (wisp.SessionUpgrader), the self endpoint
// (wisp.Selfer), session tokens (wisp.TokenKeeper), locking and unlocking (wisp.Locker), daemon tokens
// (wisp.DaemonTokenKeeper), browser login codes (wisp.LoginIssuer), and lowering a group's policy
// (wisp.PolicyReducer); otherwise they fail with unsupported. wisp.Creator decides between 201 and 200 for starts and
// group declarations.
package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi/local"
	"github.com/nmeilick/wisp/httpapi/wire"
	"github.com/nmeilick/wisp/stream/ws"
)

// Options configure a [Handler].
type Options struct {
	// Listener is the kind of listener the handler serves, which decides the principal of every request (docs/api.md
	// section 3.2). The zero value is api.ListenerAmbient, which requires connections from a checked local listener
	// (package local) and refuses requests without a peer identity.
	Listener api.ListenerKind
	// Principal builds the principal of a request on a host listener; it is required for api.ListenerHost. On
	// api.ListenerToken it is optional and replaces the default principal (remote, the client's address, and the
	// tokens [RequestTokens] reads), so a network layer in front of the handler can add what it authenticated; the
	// concurrency limits still count per client address there. It is unused on ambient listeners. An *api.Error it
	// returns answers the request.
	Principal func(r *http.Request) (api.Principal, error)
	// Scope returns the service that acts for a principal. Nil uses the service's wisp.Scoper As method. A service
	// that cannot be scoped is used as it is on ambient listeners, and refused on token and host listeners.
	Scope func(p api.Principal) wisp.Service
	// Limits bound request bodies (MaxRequestBytes) and stream frames (MaxFrameBytes); zero fields take
	// api.DefaultLimits. The service validates requests against its own limits.
	Limits api.Limits
	// AllowedHosts lists the Host header values (without port; "*" allows any) the handler serves. Nil allows
	// localhost, 127.0.0.1, and ::1, except on host listeners, where nil allows any host.
	AllowedHosts []string
	// AllowedOrigins lists browser origins ("https://example.com") allowed besides the request's own origin.
	AllowedOrigins []string
	// MaxRequests bounds the requests a principal has in flight (request_limit); zero means 64.
	MaxRequests int
	// MaxStreams bounds the streams a principal has open (stream_limit); zero means 256.
	MaxStreams int
	// KnownToken reports whether a token is or was a token of the server (valid, expired, or removed). On token
	// listeners whose principal the handler builds, every request that presents an unknown token counts toward its
	// client's backoff, whatever the answer, so neither a 401 nor a list that silently leaves sessions out lets a
	// client guess quickly, while a client still presenting a removed token is not taken for a guesser. Without it,
	// only answers with unauthorized count.
	KnownToken func(token string) bool
	// StreamWriteTimeout bounds each write to a stream client; zero means one minute.
	StreamWriteTimeout time.Duration
	Logger             *slog.Logger
}

// Handler serves the wire API for one listener. Create it with [New].
type Handler struct {
	svc      wisp.Service
	o        Options
	limits   api.Limits
	log      *slog.Logger
	mux      *http.ServeMux
	hosts    []string
	requests limiter
	streams  limiter
	guesses  backoff

	ctx      context.Context // ends every stream on Shutdown
	cancel   context.CancelFunc
	smu      sync.Mutex // guards stopping against streams starting while Shutdown waits
	stopping bool
	wg       sync.WaitGroup
}

// New returns a handler that serves svc according to o.
func New(svc wisp.Service, o Options) *Handler {
	if o.Listener == "" {
		o.Listener = api.ListenerAmbient
	}
	if o.MaxRequests <= 0 {
		o.MaxRequests = 64
	}
	if o.MaxStreams <= 0 {
		o.MaxStreams = 256
	}
	h := &Handler{
		svc:      svc,
		o:        o,
		limits:   fillLimits(o.Limits),
		log:      o.Logger,
		mux:      http.NewServeMux(),
		requests: limiter{max: o.MaxRequests, code: api.CodeRequestLimit, what: "requests in flight"},
		streams:  limiter{max: o.MaxStreams, code: api.CodeStreamLimit, what: "open streams"},
		guesses:  backoff{now: time.Now},
	}
	if h.log == nil {
		h.log = slog.New(slog.DiscardHandler)
	}
	switch {
	case o.AllowedHosts != nil:
		h.hosts = o.AllowedHosts
	case o.Listener == api.ListenerHost:
		h.hosts = []string{"*"}
	default:
		h.hosts = []string{"localhost", "127.0.0.1", "::1"}
	}
	h.ctx, h.cancel = context.WithCancel(context.Background())
	h.routes()
	return h
}

func fillLimits(l api.Limits) api.Limits {
	d := api.DefaultLimits()
	if l.MaxCols <= 0 {
		d.MaxRequestBytes, d.MaxFrameBytes = l.MaxRequestBytes, l.MaxFrameBytes
		l = d
	}
	if l.MaxRequestBytes <= 0 {
		l.MaxRequestBytes = api.DefaultLimits().MaxRequestBytes
	}
	if l.MaxFrameBytes <= 0 {
		l.MaxFrameBytes = api.DefaultLimits().MaxFrameBytes
	}
	return l
}

// Shutdown ends every open stream with end{shutdown} and waits until they are gone or ctx ends. Call it next to
// http.Server.Shutdown, which does not track the hijacked connections of WebSocket streams.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.smu.Lock()
	h.stopping = true
	h.smu.Unlock()
	h.cancel()
	done := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// track counts a stream for Shutdown, or fails with stopping once Shutdown began.
func (h *Handler) track() (func(), error) {
	h.smu.Lock()
	defer h.smu.Unlock()
	if h.stopping {
		return nil, api.Errorf(api.CodeStopping, "the server is shutting down")
	}
	h.wg.Add(1)
	return h.wg.Done, nil
}

// ServeHTTP checks the Host and Origin headers and dispatches the request.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.hostAllowed(r.Host) {
		h.fail(w, r, api.Errorf(api.CodeForbidden, "the host %q is not served here", r.Host))
		return
	}
	if err := h.checkOrigin(r); err != nil {
		h.fail(w, r, err)
		return
	}
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) hostAllowed(host string) bool {
	name := host
	if hn, _, err := net.SplitHostPort(host); err == nil {
		name = hn
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "["), "]")
	for _, a := range h.hosts {
		if a == "*" || strings.EqualFold(a, name) {
			return true
		}
	}
	return false
}

// checkOrigin refuses browser requests from other origins, for every method: a page elsewhere may neither change
// nor read anything, and DNS rebinding is caught by the Host check.
func (h *Handler) checkOrigin(r *http.Request) error {
	origin := r.Header.Get("Origin")
	if origin == "" {
		switch r.Header.Get("Sec-Fetch-Site") {
		case "cross-site", "same-site":
			return api.Errorf(api.CodeForbidden, "cross-origin requests are not allowed")
		}
		return nil
	}
	if u, err := url.Parse(origin); err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host) {
		return nil
	}
	for _, a := range h.o.AllowedOrigins {
		if strings.EqualFold(strings.TrimSuffix(a, "/"), origin) {
			return nil
		}
	}
	return api.Errorf(api.CodeForbidden, "the origin %q is not allowed", origin)
}

// maxTokens bounds the tokens one request may present.
const maxTokens = 16

// principal builds the principal of a request. self selects the self credential's principal on local listeners.
func (h *Handler) principal(r *http.Request, self bool) (api.Principal, error) {
	p, _, err := h.identify(r, self)
	return p, err
}

// identify builds the principal of a request and the identity its concurrency limits count against: the peer's
// user on local listeners and the client's address on token listeners, never a single connection or process.
func (h *Handler) identify(r *http.Request, self bool) (api.Principal, string, error) {
	p, who, err := h.identity(r, self)
	if err != nil {
		return p, "", err
	}
	return p, limitKey(p, who), nil
}

func (h *Handler) identity(r *http.Request, self bool) (api.Principal, string, error) {
	if h.o.Listener == api.ListenerHost {
		if h.o.Principal == nil {
			return api.Principal{}, "", api.Errorf(api.CodeInternal, "the host listener has no principal hook")
		}
		p, err := h.o.Principal(r)
		return p, p.ID, err
	}
	if h.o.Listener == api.ListenerToken && h.o.Principal != nil {
		p, err := h.o.Principal(r)
		return p, remoteHost(r), err
	}
	tokens, err := RequestTokens(r)
	if err != nil {
		return api.Principal{}, "", err
	}
	switch h.o.Listener {
	case api.ListenerAmbient:
		peer, ok := local.PeerFrom(r.Context())
		if !ok {
			return api.Principal{}, "", api.Errorf(api.CodeUnauthorized, "this listener serves only checked local connections")
		}
		user := local.Peer{UID: peer.UID, SID: peer.SID}.String() // the user, not the process
		if self {
			return api.Principal{Kind: api.PrincipalSelf, Tokens: tokens}, user, nil
		}
		return api.Principal{Kind: api.PrincipalLocal, ID: peer.String(), Tokens: tokens}, user, nil
	case api.ListenerToken:
		host := remoteHost(r)
		return api.Principal{Kind: api.PrincipalRemote, ID: host, Tokens: tokens}, host, nil
	}
	return api.Principal{}, "", api.Errorf(api.CodeInternal, "unknown listener kind %q", h.o.Listener)
}

// remoteHost is the client's address without its port.
func remoteHost(r *http.Request) string {
	if hn, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return hn
	}
	return r.RemoteAddr
}

// RequestTokens reads the tokens a request presents: the bearer token, Wisp-Token headers, and the WebSocket
// credential of a browser (docs/api.md section 3.1). It fails with unauthorized for another Authorization scheme,
// more than 16 tokens, or a malformed token.
func RequestTokens(r *http.Request) ([]string, error) {
	var tokens []string
	if a := r.Header.Get("Authorization"); a != "" {
		scheme, tok, ok := strings.Cut(a, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return nil, api.Errorf(api.CodeUnauthorized, "only bearer tokens are accepted")
		}
		tokens = append(tokens, strings.TrimSpace(tok))
	}
	tokens = append(tokens, r.Header.Values(wire.HeaderToken)...)
	if c, ok := ws.Credential(r); ok {
		tokens = append(tokens, c)
	}
	if len(tokens) > maxTokens {
		return nil, api.Errorf(api.CodeUnauthorized, "at most %d tokens per request", maxTokens)
	}
	for _, t := range tokens {
		if api.CheckToken(t) != nil {
			return nil, api.Errorf(api.CodeUnauthorized, "a presented token is malformed")
		}
	}
	return tokens, nil
}

// scope returns the service acting for p, or nil when the service cannot be scoped and the listener is not ambient,
// where every peer is the server's own user.
func (h *Handler) scope(p api.Principal) wisp.Service {
	if h.o.Scope != nil {
		return h.o.Scope(p)
	}
	if sc, ok := h.svc.(wisp.Scoper); ok {
		return sc.As(p)
	}
	if h.o.Listener != api.ListenerAmbient {
		return nil
	}
	return h.svc
}

// limitKey identifies a principal for the concurrency limits without keeping its tokens: who is the identity the
// listener vouches for (a user or an address), so many connections of one principal share their limits.
func limitKey(p api.Principal, who string) string {
	sum := sha256.New()
	for _, t := range p.Tokens {
		_, _ = io.WriteString(sum, t)
		sum.Write([]byte{0})
	}
	return string(p.Kind) + "\x00" + who + "\x00" + hex.EncodeToString(sum.Sum(nil))
}

// call is one authorized REST request.
type call struct {
	h   *Handler
	w   http.ResponseWriter
	r   *http.Request
	ctx context.Context
	svc wisp.Service
	p   api.Principal
}

// handle registers a REST route whose function runs with the request's scoped service and a request slot.
func (h *Handler) handle(pattern string, fn func(c *call) error) {
	h.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		c, release, err := h.begin(w, r, false, &h.requests)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		defer release()
		if err := fn(c); err != nil {
			h.fail(w, r, err)
		}
	})
}

func (h *Handler) begin(w http.ResponseWriter, r *http.Request, self bool, l *limiter) (*call, func(), error) {
	p, key, err := h.identify(r, self)
	if h.guessesTokens(r) {
		if h.o.KnownToken == nil {
			if berr := h.checkBackoff(r); berr != nil {
				return nil, nil, berr
			}
		} else {
			guess := err != nil && errors.Is(err, api.CodeUnauthorized)
			for _, t := range p.Tokens {
				guess = guess || !h.o.KnownToken(t)
			}
			// Checking and counting in one step keeps a burst of parallel guesses from passing the check together.
			if d := h.guesses.attempt(guessKey(r), guess); d > 0 {
				return nil, nil, backoffError(d)
			}
		}
	}
	if err != nil {
		return nil, nil, err
	}
	svc := h.scope(p)
	if svc == nil {
		h.log.Error("the service cannot be scoped to principals; refusing requests on a non-ambient listener")
		return nil, nil, api.Errorf(api.CodeInternal, "the server cannot authorize this request")
	}
	release, err := l.acquire(key)
	if err != nil {
		return nil, nil, err
	}
	return &call{h: h, w: w, r: r, ctx: r.Context(), svc: svc, p: p}, release, nil
}

// json answers with a JSON body.
func (c *call) json(status int, v any) error {
	data, err := api.Encode(v)
	if err != nil {
		return err
	}
	c.w.Header().Set("Content-Type", wire.ContentJSON)
	c.w.WriteHeader(status)
	_, _ = c.w.Write(data)
	return nil
}

// noContent answers 204.
func (c *call) noContent() error {
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// noQuery fails when the request has query parameters, which this resource does not take.
func (c *call) noQuery() error {
	if c.r.URL.RawQuery == "" {
		return nil
	}
	q, err := url.ParseQuery(c.r.URL.RawQuery)
	if err != nil {
		return api.Invalid("", "malformed query: %v", err)
	}
	for k := range q {
		return api.Invalid(k, "unknown parameter")
	}
	return nil
}

// query decodes the query parameters into v strictly.
func (c *call) query(v any, skip ...string) error {
	q, err := url.ParseQuery(c.r.URL.RawQuery)
	if err != nil {
		return api.Invalid("", "malformed query: %v", err)
	}
	return wire.DecodeQuery(q, v, skip...)
}

// body decodes the JSON request body into v strictly. An empty body is the empty object. patch also accepts the
// merge-patch media type.
func (c *call) body(v any, patch bool) error {
	if err := c.noQuery(); err != nil {
		return err
	}
	limit := c.h.limits.MaxRequestBytes
	if c.r.ContentLength > limit {
		return api.Errorf(api.CodeTooLarge, "the body is larger than %d bytes", limit)
	}
	data, err := io.ReadAll(io.LimitReader(c.r.Body, limit+1))
	if err != nil {
		return api.Invalid("", "reading the body: %v", err)
	}
	if int64(len(data)) > limit {
		return api.Errorf(api.CodeTooLarge, "the body is larger than %d bytes", limit)
	}
	if len(data) == 0 {
		data = []byte("{}")
	} else {
		mt, _, err := mime.ParseMediaType(c.r.Header.Get("Content-Type"))
		if err != nil || (mt != wire.ContentJSON && !(patch && mt == wire.ContentMergePatch)) {
			want := wire.ContentJSON
			if patch {
				want = wire.ContentMergePatch
			}
			return api.Invalid("Content-Type", "the body must be %s", want)
		}
	}
	return api.Decode(data, v)
}

// fail answers with the error body of err.
func (h *Handler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return // the client went away; nobody reads the answer
	}
	e := api.AsError(err)
	if e.Code == api.CodeClosed {
		// Final only for callers in the server's process: a remote client may find a successor that adopted the
		// sessions.
		c := *e
		c.Code, c.Message = api.CodeStopping, "the server is shutting down"
		e = &c
	}
	if e.Class == "" {
		e.Class = e.Code.Class()
	}
	if e.Class == api.ClassInternal {
		h.log.Warn("request failed", "method", r.Method, "path", r.URL.Path, "err", e.Message)
	}
	if e.Code == api.CodeUnauthorized && h.o.KnownToken == nil && h.guessesTokens(r) {
		h.guesses.fail(guessKey(r))
	}
	writeError(w, e)
}

func writeError(w http.ResponseWriter, e *api.Error) {
	data, err := api.Encode(api.ErrorBody{Error: e})
	if err != nil {
		data = []byte(`{"error":{"class":"internal","code":"internal","message":"encoding the error failed"}}`)
	}
	w.Header().Set("Content-Type", wire.ContentJSON)
	w.WriteHeader(e.HTTPStatus())
	_, _ = w.Write(data)
}

// limiter counts what each principal has in use.
type limiter struct {
	mu   sync.Mutex
	n    map[string]int
	max  int
	code api.Code
	what string
}

func (l *limiter) acquire(key string) (func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == nil {
		l.n = map[string]int{}
	}
	if l.n[key] >= l.max {
		return nil, api.Errorf(l.code, "at most %d %s per principal", l.max, l.what)
	}
	l.n[key]++
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.n[key]--; l.n[key] <= 0 {
				delete(l.n, key)
			}
		})
	}, nil
}
