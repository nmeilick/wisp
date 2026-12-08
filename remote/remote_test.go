package remote_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/netserve"
	"github.com/nmeilick/wisp/remote"
	"github.com/nmeilick/wisp/wisptest"
)

const token = "wtk_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbba"

const pin = "sha256:abababababababababababababababababababababababababababababababab"

func TestStoreResolvesReferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wisp", remote.FileName)
	s, err := remote.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "work.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, s.Set("work", remote.Remote{URL: "https://work.example:8443", Pin: strings.ToUpper(pin[7:]), TokenFile: "work.token"}))
	must(t, s.Set("ci", remote.Remote{URL: "https://ci.example", TokenEnv: "CI_TOKEN"}))
	if err := s.Set("bad", remote.Remote{URL: "http://work.example"}); err == nil {
		t.Fatal("plain http to a network host was stored")
	}
	must(t, s.Save())
	if fi, _ := os.Stat(path); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("the store has mode %v", fi.Mode().Perm())
	}

	s, err = remote.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Getenv = func(k string) string {
		if k == "CI_TOKEN" {
			return token
		}
		return ""
	}
	want := client.Target{URL: "https://work.example:8443", Pin: pin, Tokens: []string{token}}
	for _, ref := range []string{"@work", "work:", "https://work.example:8443"} {
		got, err := s.Target(ref)
		if err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
		if got.URL != want.URL || got.Pin != want.Pin || len(got.Tokens) != 1 || got.Tokens[0] != token {
			t.Fatalf("%s: %+v", ref, got)
		}
	}
	if got, err := s.Target("@ci"); err != nil || got.Pin != "" || got.Tokens[0] != token {
		t.Fatalf("@ci: %+v, %v", got, err)
	}
	if got, err := s.Target("https://other.example"); err != nil || got.Pin != "" || got.Tokens != nil {
		t.Fatalf("an unknown URL: %+v, %v", got, err)
	}
	if _, err := s.Target("@nope"); err == nil {
		t.Fatal("an unknown remote resolved")
	}
	if runtime.GOOS != "windows" {
		must(t, os.Chmod(filepath.Join(filepath.Dir(path), "work.token"), 0o644))
		if _, err := s.Target("@work"); err == nil || !strings.Contains(err.Error(), "other users") {
			t.Fatalf("a readable token file: %v", err)
		}
	}

	must(t, os.WriteFile(path, []byte("[remote.x]\nurl = \"https://x.example\"\npassword = \"no\"\n"), 0o600))
	if _, err := remote.Load(path); err == nil {
		t.Fatal("an unknown key loaded")
	}
}

func TestTrustNeedsAnExplicitDecision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	srv, err := netserve.Listen(ctx, netserve.Config{Addr: "127.0.0.1:0", TLS: netserve.TLSOn, StateDir: t.TempDir(),
		Service: wisptest.New(wisptest.Options{})})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	url := srv.URL()

	_, err = remote.Trust(ctx, url, remote.TrustOptions{})
	if !errors.Is(err, remote.ErrUntrusted) || !strings.Contains(err.Error(), srv.Pin()) {
		t.Fatalf("no decision: %v", err)
	}
	if _, err := remote.Trust(ctx, url, remote.TrustOptions{Pin: pin}); !errors.Is(err, remote.ErrPinMismatch) {
		t.Fatalf("a wrong pin: %v", err)
	}
	refuse := func(remote.Peer) (bool, error) { return false, nil }
	if _, err := remote.Trust(ctx, url, remote.TrustOptions{Confirm: refuse}); !errors.Is(err, remote.ErrUntrusted) {
		t.Fatalf("a refused key: %v", err)
	}
	var shown remote.Peer
	accept := func(p remote.Peer) (bool, error) { shown = p; return true, nil }
	got, err := remote.Trust(ctx, url, remote.TrustOptions{Confirm: accept})
	if err != nil || got != srv.Pin() || shown.Pin != got || shown.Verified {
		t.Fatalf("a confirmed key: %q, %v, shown %+v", got, err, shown)
	}
	if got, err := remote.Trust(ctx, url, remote.TrustOptions{Pin: srv.Pin()}); err != nil || got != srv.Pin() {
		t.Fatalf("the right pin: %q, %v", got, err)
	}

	s, err := remote.Load(filepath.Join(t.TempDir(), remote.FileName))
	if err != nil {
		t.Fatal(err)
	}
	must(t, s.Set("lab", remote.Remote{URL: url, Pin: got}))
	c, err := s.Dial(ctx, "@lab", client.Target{})
	if err != nil {
		t.Fatalf("dialing a trusted remote: %v", err)
	}
	defer c.Close()
	if c.Discovery().Listener != api.ListenerToken {
		t.Fatalf("listener %q", c.Discovery().Listener)
	}
}

func TestParseRef(t *testing.T) {
	for ref, want := range map[string]string{"@a": "a", "a:": "a", "https://a": "", "a": "", "@": "", ":": ""} {
		got, ok := remote.ParseRef(ref)
		if got != want || ok != (want != "") {
			t.Errorf("ParseRef(%q) = %q, %v", ref, got, ok)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
