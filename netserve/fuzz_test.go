package netserve_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/wisptest"
)

// FuzzAuthenticate sends requests with arbitrary credentials (basic auth, bearer and Wisp-Token headers, WebSocket
// subprotocol credentials, login forms) straight to a server's handler. No request may fail with a server error,
// and only a request that carries the right password or token sees the session.
func FuzzAuthenticate(f *testing.F) {
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		f.Fatal(err)
	}
	path := filepath.Join(f.TempDir(), "passwords")
	if err := os.WriteFile(path, []byte("alice:"+string(hash)+"\n"), 0o600); err != nil {
		f.Fatal(err)
	}
	pw, err := netserve.LoadPasswords(path, nil)
	if err != nil {
		f.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	ctx, cancel := context.WithCancel(context.Background())
	f.Cleanup(cancel)
	svc := wisptest.New(wisptest.Options{Authorizer: authorizer()})
	sess, err := svc.Start(ctx, api.Spec{Name: "hidden", Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		f.Fatal(err)
	}
	srv, err := netserve.Listen(ctx, netserve.Config{Addr: "127.0.0.1:0", Now: c.now, Service: svc,
		Auth: netserve.Auth{Passwords: pw, BasicTokens: true}})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { srv.Close() })
	host := strings.TrimPrefix(srv.URL(), "http://")
	host = strings.TrimPrefix(host, "https://")

	req := httptest.NewRequest("GET", "http://"+host+"/v1/sessions", nil)
	req.SetBasicAuth("alice", "secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), string(sess.ID())) {
		f.Fatalf("the right password does not list the session: %d %s", rec.Code, rec.Body.String())
	}

	f.Add(uint8(0), "/v1/sessions", "Basic YWxpY2U6c2VjcmV0", "", "", "")
	f.Add(uint8(0), "/v1/sessions", "Bearer "+goodToken, "wtk_x", "wisp.v1, auth."+goodToken, "")
	f.Add(uint8(1), netserve.LoginPath, "", "", "", "code=abc")
	f.Add(uint8(1), netserve.LogoutPath, "Bearer wlg_x", "", "", "")
	f.Add(uint8(0), "/v1", "Basic Og==", "a", "auth.", "")
	f.Add(uint8(0), "/index.html", "basic !!!", "", "", "")
	f.Fuzz(func(t *testing.T, ip uint8, path, authz, token, protocol, body string) {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		u, err := url.ParseRequestURI(path)
		if err != nil {
			return
		}
		req := httptest.NewRequest(method, "http://"+host+"/", strings.NewReader(body))
		req.URL, req.RequestURI = u, u.RequestURI()
		req.RemoteAddr = "127.0.0." + string(rune('0'+ip%10)) + ":5000"
		for k, v := range map[string]string{"Authorization": authz, "Wisp-Token": token, "Sec-WebSocket-Protocol": protocol} {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		c.add(time.Minute) // backoffs end, so every input reaches the checks
		if rec.Code >= 500 {
			t.Fatalf("%s %q answered %d: %s", method, path, rec.Code, rec.Body.String())
		}
		// Tokens the server cannot check go to the authorizer, which lets only the right ones see the session.
		user, pass, _ := req.BasicAuth()
		if strings.Contains(rec.Body.String(), string(sess.ID())) && (user != "alice" || pass != "secret") &&
			!strings.Contains(pass+authz+token+protocol, goodToken) {
			t.Fatalf("%q answered %d with the session without a valid credential: %q %q %q", path, rec.Code, authz, token, protocol)
		}
	})
}
