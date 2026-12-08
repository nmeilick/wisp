package netserve_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/stream/ws"
	"github.com/nmeilick/wisp/wisptest"
)

const goodToken = "wtk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// authorizer allows principals named after a password user or a login, and principals with goodToken.
func authorizer() wisp.Authorizer {
	return wisp.AuthorizerFunc(func(_ context.Context, p api.Principal, a api.Action, _ api.Target) error {
		if a == api.ActionDiscover || strings.HasPrefix(p.ID, "user:") || strings.HasPrefix(p.ID, "login:") ||
			slices.Contains(p.Tokens, goodToken) {
			return nil
		}
		return api.Errorf(api.CodeUnauthorized, "no valid credential")
	})
}

type fixture struct {
	srv   *netserve.Server
	svc   *wisptest.Service
	clock *clock
	http  *http.Client
}

// serve starts a server for cfg on a loopback port.
func serve(t *testing.T, cfg netserve.Config) *fixture {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	svc := wisptest.New(wisptest.Options{Authorizer: authorizer()})
	if cfg.Addr == "" {
		cfg.Addr = "127.0.0.1:0"
	}
	cfg.Service = svc
	cfg.Now = c.now
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := netserve.Listen(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	tr := &http.Transport{TLSClientConfig: pinned(srv.Pin())}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return &fixture{srv: srv, svc: svc, clock: c, http: &http.Client{Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// pinned returns a client TLS configuration that trusts only the key with the given pin.
func pinned(pin string) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if got := netserve.Pin(cs.PeerCertificates[0]); got != pin {
				return errors.New("pin mismatch: " + got)
			}
			return nil
		},
	}
}

func (f *fixture) do(t *testing.T, method, path string, body io.Reader, hdr http.Header) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL()+path, body)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		if k == "Host" {
			req.Host = v[0]
			continue
		}
		req.Header[k] = v
	}
	resp, err := f.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp
}

func basic(user, pw string) http.Header {
	r, _ := http.NewRequest("GET", "/", nil)
	r.SetBasicAuth(user, pw)
	return r.Header
}

func TestTLSRequires13AndPrefersMLKEM(t *testing.T) {
	f := serve(t, netserve.Config{TLS: netserve.TLSOn, StateDir: t.TempDir()})
	addr := f.srv.Addr().String()

	old := pinned(f.srv.Pin())
	old.MaxVersion = tls.VersionTLS12
	if c, err := tls.Dial("tcp", addr, old); err == nil {
		c.Close()
		t.Fatal("a TLS 1.2 client got through")
	}

	cfg := pinned(f.srv.Pin())
	cfg.NextProtos = []string{"h2", "http/1.1"}
	c, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cs := c.ConnectionState()
	c.Close()
	if cs.Version != tls.VersionTLS13 || cs.CurveID != tls.X25519MLKEM768 || cs.NegotiatedProtocol != "http/1.1" {
		t.Fatalf("version %x, curve %v, alpn %q", cs.Version, cs.CurveID, cs.NegotiatedProtocol)
	}

	// The wire client pins the key and reaches the API with a token; another pin is refused.
	cl, err := client.Dial(context.Background(), client.Target{URL: f.srv.URL(), Pin: f.srv.Pin(), Tokens: []string{goodToken}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.List(context.Background(), api.Filter{}); err != nil {
		t.Fatalf("List with a token: %v", err)
	}
	ev, err := cl.Events(context.Background(), api.EventFilter{})
	if err != nil {
		t.Fatalf("a stream through the listener: %v", err)
	}
	if _, err := ev.Recv(context.Background()); err != nil {
		t.Fatalf("the first frame of a stream: %v", err)
	}
	_ = ev.Close(context.Background())
	cl.Close()
	wrong := "sha256:" + strings.Repeat("00", 32)
	if _, err := client.Dial(context.Background(), client.Target{URL: f.srv.URL(), Pin: wrong}); err == nil ||
		!strings.Contains(err.Error(), "does not match the pin") {
		t.Fatalf("a wrong pin: %v", err)
	}
}

func TestGeneratedCertificateIsReused(t *testing.T) {
	dir := t.TempDir()
	first := serve(t, netserve.Config{TLS: netserve.TLSOn, StateDir: dir, Names: []string{"wisp.example"}})
	second := serve(t, netserve.Config{TLS: netserve.TLSOn, StateDir: dir, Names: []string{"other.example"}})
	if first.srv.Pin() == "" || first.srv.Pin() != second.srv.Pin() {
		t.Fatalf("pins %q and %q: the key was not reused", first.srv.Pin(), second.srv.Pin())
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{netserve.KeyFileName, netserve.CertFileName} {
			fi, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf("%s has mode %v", name, fi.Mode().Perm())
			}
		}
	}
	// The reissued certificate covers the new name, so its Host is served.
	if resp := second.do(t, "GET", "/v1", nil, http.Header{"Host": {"other.example"}}); resp.StatusCode != 200 {
		t.Fatalf("discovery for a configured name: %d", resp.StatusCode)
	}
}

func TestBasicAuthAndBackoff(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	argon, err := netserve.HashPassword([]byte("hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "passwords")
	if err := os.WriteFile(path, []byte("# users\nalice:"+string(hash)+"\nbob:"+argon+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pw, err := netserve.LoadPasswords(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := serve(t, netserve.Config{Auth: netserve.Auth{Passwords: pw, BasicTokens: true}})

	for _, h := range []http.Header{basic("alice", "secret"), basic("bob", "hunter2"), basic("", goodToken)} {
		if resp := f.do(t, "GET", "/v1/sessions", nil, h); resp.StatusCode != 200 {
			t.Fatalf("%v: status %d", h, resp.StatusCode)
		}
	}
	if !slices.ContainsFunc(f.svc.Principals(), func(p api.Principal) bool { return slices.Contains(p.Tokens, goodToken) }) {
		t.Fatal("a token given as the basic password did not reach the service")
	}
	resp := f.do(t, "GET", "/v1/sessions", nil, nil)
	if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("no credential: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	for range 5 {
		if resp := f.do(t, "GET", "/v1/sessions", nil, basic("alice", "wrong")); resp.StatusCode != 401 {
			t.Fatalf("a wrong password: %d", resp.StatusCode)
		}
	}
	// Unchecked tokens and answers that are not 401 never end a backoff.
	junk := "wtk_" + strings.Repeat("c", 51) + "a"
	f.do(t, "GET", "/v1//sessions", nil, http.Header{"Wisp-Token": {junk}})
	resp = f.do(t, "GET", "/v1/sessions", nil, basic("alice", "wrong"))
	if resp.StatusCode != 401 {
		t.Fatalf("the sixth failure: %d", resp.StatusCode)
	}
	// Now the client waits, even with the right password, before any hash is checked.
	resp = f.do(t, "GET", "/v1/sessions", nil, basic("alice", "secret"))
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" ||
		resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("backed off: %d %q, %s", resp.StatusCode, resp.Header.Get("Retry-After"), resp.Header.Get("Content-Type"))
	}
	f.clock.add(2 * time.Second)
	if resp := f.do(t, "GET", "/v1/sessions", nil, basic("alice", "secret")); resp.StatusCode != 200 {
		t.Fatalf("after the backoff: %d", resp.StatusCode)
	}
}

func TestAllowList(t *testing.T) {
	f := serve(t, netserve.Config{Allow: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}})
	req, _ := http.NewRequest("GET", f.srv.URL()+"/v1", nil)
	if resp, err := f.http.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("a client outside the allow list got status %d", resp.StatusCode)
	}
}

func TestHostAndOrigin(t *testing.T) {
	f := serve(t, netserve.Config{AllowedHosts: []string{"127.0.0.1", "*.example.com"}})
	tok := http.Header{"Authorization": {"Bearer " + goodToken}}
	cases := []struct {
		hdr  http.Header
		want int
	}{
		{tok, 200},
		{http.Header{"Authorization": tok["Authorization"], "Host": {"evil.test"}}, 403},
		{http.Header{"Authorization": tok["Authorization"], "Host": {"a.example.com"}}, 200},
		{http.Header{"Authorization": tok["Authorization"], "Origin": {"http://evil.test"}}, 403},
		{http.Header{"Authorization": tok["Authorization"], "Origin": {f.srv.URL()}}, 200},
	}
	for _, c := range cases {
		if resp := f.do(t, "GET", "/v1/sessions", nil, c.hdr); resp.StatusCode != c.want {
			t.Errorf("%v: status %d, want %d", c.hdr, resp.StatusCode, c.want)
		}
	}
}

// TestLoginIsSingleUseAndExpires logs a browser in with a code: the answer leaves a credential for session storage
// and sets no cookie, the credential works as a header and as the WebSocket credential, and codes and logins end.
func TestLoginIsSingleUseAndExpires(t *testing.T) {
	f := serve(t, netserve.Config{})
	code, _, err := f.srv.IssueLogin()
	if err != nil {
		t.Fatal(err)
	}
	post := func(code string) (*http.Response, string) {
		req, err := http.NewRequest("POST", f.srv.URL()+netserve.LoginPath, strings.NewReader(url.Values{"code": {code}}.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "null")
		resp, err := f.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	resp, page := post(code)
	if resp.StatusCode != 200 || len(resp.Cookies()) != 0 || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("login: %d, cookies %v", resp.StatusCode, resp.Cookies())
	}
	m := regexp.MustCompile(`<meta name="wisp-login" content="(` + netserve.LoginPrefix + `[A-Za-z0-9_-]+)">`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("the login answer carries no credential:\n%s", page)
	}
	cred := m[1]
	script := regexp.MustCompile(`<script>(.*)</script>`).FindStringSubmatch(page)
	if script == nil || !strings.Contains(script[1], netserve.LoginStorageKey) {
		t.Fatalf("the login answer has no script that stores the credential:\n%s", page)
	}
	sum := sha256.Sum256([]byte(script[1]))
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") ||
		strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("the policy %q does not allow exactly the page's script", csp)
	}

	bearer := http.Header{"Authorization": {"Bearer " + cred}}
	if resp := f.do(t, "GET", "/v1/sessions", nil, bearer); resp.StatusCode != 200 {
		t.Fatalf("with the login credential as a bearer token: %d", resp.StatusCode)
	}
	if resp := f.do(t, "GET", "/v1/sessions", nil, http.Header{"Cookie": {"wisp-login=" + cred}}); resp.StatusCode != 401 {
		t.Fatalf("with the credential as a cookie: %d", resp.StatusCode)
	}
	wsURL := "ws" + strings.TrimPrefix(f.srv.URL(), "http") + "/v1/events"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := ws.Dial(ctx, wsURL, ws.DialOptions{HTTPClient: f.http, Credential: cred})
	if err != nil {
		t.Fatalf("an events stream with the login as the WebSocket credential: %v", err)
	}
	_ = conn.Close()
	if _, resp, err := ws.Dial(ctx, wsURL, ws.DialOptions{HTTPClient: f.http}); err == nil || resp == nil || resp.StatusCode != 401 {
		t.Fatalf("an events stream without a credential: %v", err)
	}

	if resp, _ := post(code); resp.StatusCode != 401 {
		t.Fatalf("a used code: %d", resp.StatusCode)
	}
	late, _, _ := f.srv.IssueLogin()
	f.clock.add(netserve.DefaultLoginCodeTTL)
	if resp, _ := post(late); resp.StatusCode != 401 {
		t.Fatalf("an expired code: %d", resp.StatusCode)
	}
	if resp := f.do(t, "POST", netserve.LogoutPath, nil, http.Header{"Authorization": bearer["Authorization"],
		"Origin": {"http://evil.test"}}); resp.StatusCode != 403 {
		t.Fatalf("a cross-origin logout: %d", resp.StatusCode)
	}
	f.clock.add(netserve.DefaultLoginTTL)
	if resp := f.do(t, "GET", "/v1/sessions", nil, bearer); resp.StatusCode != 401 {
		t.Fatalf("an expired login: %d", resp.StatusCode)
	}

	code, _, _ = f.srv.IssueLogin()
	_, page = post(code)
	cred = regexp.MustCompile(`content="(` + netserve.LoginPrefix + `[^"]+)"`).FindStringSubmatch(page)[1]
	bearer = http.Header{"Authorization": {"Bearer " + cred}}
	if resp := f.do(t, "POST", netserve.LogoutPath, nil, bearer); resp.StatusCode != 204 {
		t.Fatalf("logout: %d", resp.StatusCode)
	}
	if resp := f.do(t, "GET", "/v1/sessions", nil, bearer); resp.StatusCode != 401 {
		t.Fatalf("after logout: %d", resp.StatusCode)
	}

	dir := t.TempDir()
	path, err := f.srv.WriteLoginFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `action="`+f.srv.URL()+netserve.LoginPath+`"`) {
		t.Fatalf("the login page does not post to the listener:\n%s", data)
	}
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("the login page has mode %v", fi.Mode().Perm())
	}
}

func TestPlainLoopbackByDefaultTLSElsewhere(t *testing.T) {
	f := serve(t, netserve.Config{})
	if f.srv.Secure() || !strings.HasPrefix(f.srv.URL(), "http://127.0.0.1:") {
		t.Fatalf("loopback listener: secure %v, URL %s", f.srv.Secure(), f.srv.URL())
	}
	// An unspecified address is not loopback, so TLS is on without asking.
	g := serve(t, netserve.Config{Addr: "0.0.0.0:0", StateDir: t.TempDir()})
	if !g.srv.Secure() || g.srv.Pin() == "" {
		t.Fatalf("network listener: secure %v, pin %q", g.srv.Secure(), g.srv.Pin())
	}
}

func TestUICredentials(t *testing.T) {
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ui") })
	junk := http.Header{"Wisp-Token": {"wtk_" + strings.Repeat("c", 51) + "a"}}
	good := http.Header{"Wisp-Token": {goodToken}}

	// The UI's static files carry no secrets, and a browser cannot add its login header to a page load.
	f := serve(t, netserve.Config{UI: ui})
	if resp := f.do(t, "GET", "/index.html", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("the UI without a credential: %d", resp.StatusCode)
	}
	b := serve(t, netserve.Config{UI: ui, Auth: netserve.Auth{BasicTokens: true}})
	if resp := b.do(t, "GET", "/index.html", nil, nil); resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("the UI on a basic-auth listener without a credential: %d", resp.StatusCode)
	}

	// Without a token check, each 401 the authorizer answers to tokens counts, and a valid token does not clear it.
	for range 6 {
		if resp := f.do(t, "GET", "/v1/daemon", nil, junk); resp.StatusCode != 401 {
			t.Fatalf("an invalid token: %d", resp.StatusCode)
		}
		f.do(t, "GET", "/v1/daemon", nil, good)
	}
	if resp := f.do(t, "GET", "/v1/daemon", nil, junk); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("token guessing was not slowed down: %d", resp.StatusCode)
	}

	check := func(_ context.Context, tokens []string) (bool, error) { return slices.Contains(tokens, goodToken), nil }
	g := serve(t, netserve.Config{UI: ui, TokenCheck: check})
	if resp := g.do(t, "GET", "/v1/sessions", nil, good); resp.StatusCode != 200 {
		t.Fatalf("the API with a checked token: %d", resp.StatusCode)
	}
	if resp := g.do(t, "GET", "/v1/sessions", nil, junk); resp.StatusCode != 401 {
		t.Fatalf("the API with an invalid token: %d", resp.StatusCode)
	}
}
