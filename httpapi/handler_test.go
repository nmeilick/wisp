package httpapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/stream"
	"github.com/nmeilick/wisp/stream/ws"
	"github.com/nmeilick/wisp/wisptest"
)

type server struct {
	h      *httpapi.Handler
	http   *http.Client
	target client.Target
}

// start serves svc with o on a local listener.
func start(t *testing.T, svc *wisptest.Service, o httpapi.Options) *server {
	t.Helper()
	l, target, dial := testListener(t)
	h := httpapi.New(svc, o)
	srv := httpapi.NewServer(h, nil)
	go srv.Serve(l)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = srv.Shutdown(ctx)
	})
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
	t.Cleanup(tr.CloseIdleConnections)
	return &server{h: h, http: &http.Client{Transport: tr}, target: target}
}

// do sends a request and returns the status and the error body, if any.
func (s *server) do(t *testing.T, method, path, body string, header map[string]string) (int, *api.Error) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://localhost"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	var eb api.ErrorBody
	if err := json.Unmarshal(data, &eb); err != nil || eb.Error == nil {
		t.Fatalf("%s %s: status %d without an error body: %s", method, path, resp.StatusCode, data)
	}
	if eb.Error.HTTPStatus() != resp.StatusCode {
		t.Errorf("%s %s: status %d does not match class %s", method, path, resp.StatusCode, eb.Error.Class)
	}
	return resp.StatusCode, eb.Error
}

func expect(t *testing.T, what string, e *api.Error, code api.Code, field string) {
	t.Helper()
	if e == nil || e.Code != code || e.Field != field {
		t.Errorf("%s: got %+v, want %s on %q", what, e, code, field)
	}
}

func TestHostAndOriginChecks(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	s := start(t, svc, httpapi.Options{AllowedOrigins: []string{"https://app.example"}})
	_, e := s.do(t, "GET", "/v1/sessions", "", map[string]string{"Host": "rebound.example"})
	expect(t, "foreign host", e, api.CodeForbidden, "")
	_, e = s.do(t, "GET", "/v1/sessions", "", map[string]string{"Origin": "https://evil.example"})
	expect(t, "foreign origin", e, api.CodeForbidden, "")
	_, e = s.do(t, "GET", "/v1/sessions", "", map[string]string{"Sec-Fetch-Site": "cross-site"})
	expect(t, "cross-site fetch", e, api.CodeForbidden, "")
	_, e = s.do(t, "GET", "/v1/sessions", "", map[string]string{"Origin": "null"})
	expect(t, "null origin", e, api.CodeForbidden, "")
	for _, origin := range []string{"http://localhost", "https://app.example"} {
		if st, e := s.do(t, "GET", "/v1/sessions", "", map[string]string{"Origin": origin}); st != 200 {
			t.Errorf("origin %s: %d %+v", origin, st, e)
		}
	}
	// A stream from another origin is refused before the upgrade, so nothing is opened.
	ss := must(svc.Start(context.Background(), api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))
	_, e = s.do(t, "GET", "/v1/sessions/a/attach", "", map[string]string{"Origin": "https://evil.example",
		"Upgrade": "websocket", "Connection": "Upgrade", "Sec-WebSocket-Version": "13",
		"Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==", "Sec-WebSocket-Protocol": "wisp.v1"})
	expect(t, "foreign stream", e, api.CodeForbidden, "")
	if cl := must(ss.Clients(context.Background())); len(cl) != 0 {
		t.Errorf("a refused stream opened a client: %+v", cl)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestStrictRequests(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	s := start(t, svc, httpapi.Options{Limits: api.Limits{MaxRequestBytes: 256}})
	must(svc.Start(context.Background(), api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))

	_, e := s.do(t, "POST", "/v1/sessions/a/input", `{"steps":[{"text":"x","bogus":1}]}`, nil)
	expect(t, "unknown member", e, api.CodeBadRequest, "steps[0].bogus")
	_, e = s.do(t, "POST", "/v1/sessions/a/input", `{"steps":[{"text":"x"}]} {}`, nil)
	expect(t, "trailing data", e, api.CodeBadRequest, "")
	_, e = s.do(t, "GET", "/v1/sessions/a/screen?tail=2&colour=1", "", nil)
	expect(t, "unknown parameter", e, api.CodeBadRequest, "colour")
	_, e = s.do(t, "GET", "/v1/sessions/a?x=1", "", nil)
	expect(t, "parameter on a resource without any", e, api.CodeBadRequest, "x")
	_, e = s.do(t, "POST", "/v1/sessions/a/resize", `{"cols":80,"rows":24}`, map[string]string{"Content-Type": "text/plain"})
	expect(t, "wrong media type", e, api.CodeBadRequest, "Content-Type")
	_, e = s.do(t, "POST", "/v1/sessions/a/input", `{"steps":[{"text":"`+strings.Repeat("x", 300)+`"}]}`, nil)
	expect(t, "large body", e, api.CodeTooLarge, "")
	_, e = s.do(t, "GET", "/v1/nothing", "", nil)
	expect(t, "unknown path", e, api.CodeNoRoute, "")
	_, e = s.do(t, "POST", "/v1/sessions/a/screen", "", nil)
	expect(t, "wrong method", e, api.CodeNoRoute, "")
	_, e = s.do(t, "GET", "/v1/sessions/nope", "", nil)
	expect(t, "missing session", e, api.CodeNoSession, "")
	if st, e := s.do(t, "PATCH", "/v1/sessions/a", `{"name":"b"}`,
		map[string]string{"Content-Type": "application/merge-patch+json"}); st != 200 {
		t.Errorf("merge patch: %d %+v", st, e)
	}
	if st, _ := s.do(t, "GET", "/v1/groups/x/members/y", "", nil); st != 404 {
		t.Errorf("missing member: %d", st)
	}
}

func TestPrincipals(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	s := start(t, svc, httpapi.Options{})
	tok1, _ := api.NewToken(nil)
	tok2 := "human-chosen-secret"
	if st, e := s.do(t, "GET", "/v1/sessions", "", map[string]string{"Authorization": "Bearer " + tok1,
		"Wisp-Token": tok2}); st != 200 {
		t.Fatalf("%d %+v", st, e)
	}
	ps := svc.Principals()
	p := ps[len(ps)-1]
	if p.Kind != api.PrincipalLocal || !strings.Contains(p.ID, "pid:") || len(p.Tokens) != 2 ||
		p.Tokens[0] != tok1 || p.Tokens[1] != tok2 {
		t.Errorf("principal = %v %q", p, p.Tokens)
	}
	_, e := s.do(t, "GET", "/v1/sessions", "", map[string]string{"Authorization": "Bearer wtk_broken"})
	expect(t, "malformed token", e, api.CodeUnauthorized, "")
	_, e = s.do(t, "GET", "/v1/sessions", "", map[string]string{"Authorization": "Basic eDp5"})
	expect(t, "other scheme", e, api.CodeUnauthorized, "")
	if st, _ := s.do(t, "GET", "/v1", "", map[string]string{"Authorization": "Bearer wtk_broken"}); st != 200 {
		t.Errorf("discovery with a bad token: %d", st)
	}

	tokenSrv := start(t, svc, httpapi.Options{Listener: api.ListenerToken})
	tokenSrv.do(t, "GET", "/v1/sessions", "", nil)
	ps = svc.Principals()
	if p := ps[len(ps)-1]; p.Kind != api.PrincipalRemote {
		t.Errorf("token listener principal = %v", p)
	}
	_, e = tokenSrv.do(t, "GET", "/v1/self", "", nil)
	expect(t, "self on a token listener", e, api.CodeNoRoute, "")
}

func TestAmbientListenerNeedsPeerIdentity(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	ts := httptest.NewServer(httpapi.New(svc, httpapi.Options{}))
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/v1/sessions")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unchecked connection got %d", resp.StatusCode)
	}
}

func TestConcurrencyLimits(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	s := start(t, svc, httpapi.Options{MaxRequests: 1, MaxStreams: 1})
	ctx := context.Background()
	must(svc.Start(ctx, api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))
	c := must(client.Dial(ctx, s.target))
	defer c.Close()
	sess := c.Session(must(c.Resolve(ctx, "a")))

	wctx, cancel := context.WithCancel(ctx)
	waiting := make(chan error, 1)
	startWait := func() {
		go func() {
			_, err := sess.Wait(wctx, api.Until{Any: []api.Condition{{Text: "never"}}})
			waiting <- err
		}()
	}
	startWait()
	var err error
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		select {
		case werr := <-waiting:
			// The wait arrived while a status request held the only slot, and was refused; send it again.
			if !errors.Is(werr, api.CodeRequestLimit) {
				t.Fatalf("the wait ended: %v", werr)
			}
			startWait()
			continue
		default:
		}
		if _, err = sess.Status(ctx); errors.Is(err, api.CodeRequestLimit) {
			break
		}
	}
	if !errors.Is(err, api.CodeRequestLimit) || !errors.Is(err, api.ClassLimit) {
		t.Errorf("second request while a wait runs: %v", err)
	}
	cancel()
	<-waiting

	a := must(sess.Attach(ctx, api.AttachOptions{}))
	_, err = sess.Attach(ctx, api.AttachOptions{})
	if !errors.Is(err, api.CodeStreamLimit) {
		t.Errorf("second stream: %v", err)
	}
	_ = a.Close(ctx)
}

func TestServePipe(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	h := httpapi.New(svc, httpapi.Options{Listener: api.ListenerHost,
		Principal: func(*http.Request) (api.Principal, error) { return api.Principal{}, nil }})
	ctx := context.Background()
	must(svc.Start(ctx, api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))
	host := api.Principal{Kind: api.PrincipalHost, ID: "gateway-user"}

	cl, sv := stream.Pair(16)
	go h.ServePipe(ctx, sv, host)
	a, err := stream.DialAttachment(ctx, cl, &api.Open{Stream: api.StreamAttach, Session: "a",
		Attach: &api.AttachOptions{}}, stream.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Ready().Session == nil {
		t.Errorf("ready without session")
	}
	_ = a.Close(ctx)
	ps := svc.Principals()
	if p := ps[len(ps)-1]; p.Kind != host.Kind || p.ID != host.ID {
		t.Errorf("pipe principal = %v", ps[len(ps)-1])
	}

	cl, sv = stream.Pair(16)
	go h.ServePipe(ctx, sv, host)
	_, err = stream.DialAttachment(ctx, cl, &api.Open{Stream: api.StreamAttach, Session: "nope",
		Attach: &api.AttachOptions{}}, stream.ClientOptions{})
	if !errors.Is(err, api.CodeNoSession) {
		t.Errorf("pipe stream to a missing session: %v", err)
	}
}

func TestLiveRecordingRoute(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	s := start(t, svc, httpapi.Options{})
	ctx := context.Background()
	must(svc.Start(ctx, api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))
	conn, _, err := ws.Dial(ctx, "http://localhost/v1/sessions/a/recording/live?frames=command", ws.DialOptions{HTTPClient: s.http})
	if err != nil {
		t.Fatal(err)
	}
	a, err := stream.DialAttachment(ctx, conn, nil, stream.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close(ctx)
	if a.Ready().Role != api.RolePreview {
		t.Errorf("live recording role = %s", a.Ready().Role)
	}
}

func TestTokenListenerBacksOffWrongTokens(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	good, _ := api.NewToken(nil)
	bad, _ := api.NewToken(nil)
	s := start(t, svc, httpapi.Options{Listener: api.ListenerToken, KnownToken: func(tok string) bool { return tok == good }})
	with := func(tokens ...string) map[string]string {
		h := map[string]string{"Authorization": "Bearer " + tokens[0]}
		if len(tokens) > 1 {
			h["Wisp-Token"] = tokens[1]
		}
		return h
	}
	for range 5 {
		if st, e := s.do(t, "GET", "/v1/sessions", "", with(good)); st != 200 {
			t.Fatalf("a valid token: %d %+v", st, e)
		}
	}
	// A wrong token counts even when it rides along with a valid one and the answer is a plain list.
	for range 3 {
		if st, e := s.do(t, "GET", "/v1/sessions", "", with(good, bad)); st != 200 {
			t.Fatalf("a wrong token next to a valid one: %d %+v", st, e)
		}
	}
	_, e := s.do(t, "GET", "/v1/sessions", "", with(good))
	expect(t, "after three wrong tokens", e, api.CodeLimit, "")
	if st, _ := s.do(t, "GET", "/v1", "", with(bad)); st != 200 {
		t.Errorf("discovery during a backoff: %d", st)
	}
}
