package webui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/webui"
	"github.com/nmeilick/wisp/wisptest"
)

func get(t *testing.T, h http.Handler, method, target string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(method, "http://localhost"+target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func checkSecurityHeaders(t *testing.T, res *http.Response) {
	t.Helper()
	want := map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"Referrer-Policy":              "no-referrer",
		"X-Frame-Options":              "DENY",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
	}
	for k, v := range want {
		if got := res.Header.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	csp := res.Header.Get("Content-Security-Policy")
	for _, d := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, d) {
			t.Errorf("CSP %q lacks %q", csp, d)
		}
	}
	if strings.Contains(csp, "unsafe-") {
		t.Errorf("CSP %q allows unsafe sources", csp)
	}
}

var (
	nonceAttr = regexp.MustCompile(`nonce="([^"]+)"`)
	assetRef  = regexp.MustCompile(`(?:src|href)="(/[^"]+)"`)
)

// TestPages checks that both pages are served with a fresh nonce in the policy and every nonce attribute, and that
// every file they reference is embedded, which catches a dist that was not rebuilt.
func TestPages(t *testing.T) {
	h := webui.Handler(webui.Options{})
	seen := map[string]bool{}
	for _, page := range []string{"/", "/index.html", "/window.html"} {
		res, body := get(t, h, "GET", page)
		if res.StatusCode != 200 {
			t.Fatalf("GET %s: status %d", page, res.StatusCode)
		}
		checkSecurityHeaders(t, res)
		if ct := res.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("GET %s: Content-Type %q", page, ct)
		}
		if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("GET %s: Cache-Control %q", page, cc)
		}
		if strings.Contains(body, "WEBUI_CSP_NONCE") {
			t.Errorf("GET %s: the nonce placeholder was not replaced", page)
		}
		m := nonceAttr.FindAllStringSubmatch(body, -1)
		if len(m) == 0 {
			t.Fatalf("GET %s: no nonce attributes", page)
		}
		nonce := m[0][1]
		for _, x := range m {
			if x[1] != nonce {
				t.Errorf("GET %s: nonce attributes differ: %q and %q", page, nonce, x[1])
			}
		}
		if !strings.Contains(res.Header.Get("Content-Security-Policy"), "style-src 'self' 'nonce-"+nonce+"'") {
			t.Errorf("GET %s: CSP %q does not allow the page's nonce", page, res.Header.Get("Content-Security-Policy"))
		}
		if seen[nonce] {
			t.Errorf("GET %s: nonce %q was used before", page, nonce)
		}
		seen[nonce] = true
		for _, ref := range assetRef.FindAllStringSubmatch(body, -1) {
			if r, _ := get(t, h, "HEAD", ref[1]); r.StatusCode != 200 {
				t.Errorf("GET %s references %s, which answers %d", page, ref[1], r.StatusCode)
			}
		}
	}
}

func TestAssets(t *testing.T) {
	h := webui.Handler(webui.Options{})
	_, page := get(t, h, "GET", "/")
	var script string
	for _, ref := range assetRef.FindAllStringSubmatch(page, -1) {
		if strings.HasPrefix(ref[1], "/assets/") && strings.HasSuffix(ref[1], ".js") {
			script = ref[1]
			break
		}
	}
	if script == "" {
		t.Fatal("the dashboard references no script")
	}
	res, body := get(t, h, "GET", script)
	if res.StatusCode != 200 || len(body) == 0 {
		t.Fatalf("GET %s: status %d, %d bytes", script, res.StatusCode, len(body))
	}
	checkSecurityHeaders(t, res)
	if ct := res.Header.Get("Content-Type"); ct != "text/javascript; charset=utf-8" {
		t.Errorf("Content-Type %q", ct)
	}
	if cc := res.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control %q, want immutable for hashed assets", cc)
	}
	if strings.Contains(res.Header.Get("Content-Security-Policy"), "nonce-") {
		t.Error("an asset's policy carries a nonce")
	}

	res, body = get(t, h, "HEAD", script)
	if res.StatusCode != 200 || body != "" || res.Header.Get("Content-Length") == "" {
		t.Errorf("HEAD %s: status %d, body %d bytes, Content-Length %q", script, res.StatusCode, len(body), res.Header.Get("Content-Length"))
	}
	if res, _ := get(t, h, "GET", "/favicon.svg"); res.Header.Get("Content-Type") != "image/svg+xml" {
		t.Errorf("favicon: status %d, Content-Type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
}

func TestRefusals(t *testing.T) {
	h := webui.Handler(webui.Options{})
	for _, p := range []string{"/nope", "/assets/", "/assets", "/v1/sessions", "/dist/index.html", "/index.html/"} {
		res, _ := get(t, h, "GET", p)
		if res.StatusCode != 404 {
			t.Errorf("GET %s: status %d, want 404", p, res.StatusCode)
		}
		checkSecurityHeaders(t, res)
	}
	res, _ := get(t, h, "POST", "/")
	if res.StatusCode != 405 || res.Header.Get("Allow") != "GET, HEAD" {
		t.Errorf("POST /: status %d, Allow %q", res.StatusCode, res.Header.Get("Allow"))
	}

	req := httptest.NewRequest("GET", "http://attacker.example/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Errorf("GET with Host attacker.example: status %d, want 403", rec.Code)
	}
	req = httptest.NewRequest("GET", "http://wisp.example:8080/", nil)
	rec = httptest.NewRecorder()
	webui.Handler(webui.Options{AllowedHosts: []string{"wisp.example"}}).ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("GET with an allowed Host: status %d, want 200", rec.Code)
	}
}

// TestMount serves the pages next to a real wire API handler on one mux.
func TestMount(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	apiHandler := httpapi.New(svc, httpapi.Options{
		Listener: api.ListenerHost,
		Principal: func(*http.Request) (api.Principal, error) {
			return api.Principal{Kind: api.PrincipalHost, ID: "test"}, nil
		},
	})
	mux := http.NewServeMux()
	webui.Mount(mux, apiHandler, webui.Options{})

	res, body := get(t, mux, "GET", "/v1")
	if res.StatusCode != 200 || !strings.Contains(body, `"api":"v1"`) {
		t.Errorf("GET /v1: status %d, body %s", res.StatusCode, body)
	}
	res, body = get(t, mux, "GET", "/v1/sessions")
	if res.StatusCode != 200 || !strings.Contains(body, `"sessions"`) {
		t.Errorf("GET /v1/sessions: status %d, body %s", res.StatusCode, body)
	}
	res, body = get(t, mux, "GET", "/")
	if res.StatusCode != 200 || !strings.Contains(body, "<title>") {
		t.Errorf("GET /: status %d", res.StatusCode)
	}
}
