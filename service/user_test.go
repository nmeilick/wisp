package service_test

import (
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/client"
	remotes "github.com/nmeilick/wisp/remote"
	"github.com/nmeilick/wisp/service"
)

func TestUserTarget(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"HOME", "XDG_CONFIG_HOME", "AppData", "XDG_RUNTIME_DIR", "LOCALAPPDATA"} {
		t.Setenv(v, home)
	}
	// The wisp command keeps its remotes list beside its config file: $XDG_CONFIG_HOME/wisp, or %APPDATA%\wisp.
	st, err := remotes.Load(filepath.Join(home, "wisp", remotes.FileName))
	if err != nil {
		t.Fatal(err)
	}
	pin := "sha256:" + strings.Repeat("a", 64)
	if err := st.Set("work", remotes.Remote{URL: "https://work.example:8443", Pin: pin, TokenEnv: "WORK_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORK_TOKEN", "remote-token")
	t.Setenv("WISP_TOKEN", "one")
	t.Setenv("WISP_TOKENS", "two, three")

	dirs, err := service.DefaultRealmDirs("wisp")
	if err != nil {
		t.Fatal(err)
	}
	ep := dirs.Endpoint()
	socket := client.Target{Unix: "/run/user.sock"}
	if runtime.GOOS == "windows" {
		socket = client.Target{Pipe: "/run/user.sock"}
	}
	for _, c := range []struct {
		name, socket, remote string
		want                 client.Target
	}{
		{"default realm", "", "", client.Target{Unix: ep.Unix, Pipe: ep.Pipe, Tokens: []string{"one", "two", "three"}}},
		{"remote by name", "", "work", client.Target{URL: "https://work.example:8443", Pin: pin,
			Tokens: []string{"remote-token", "one", "two", "three"}}},
		{"socket before remote", "/run/user.sock", "work", client.Target{Unix: socket.Unix, Pipe: socket.Pipe,
			Tokens: []string{"one", "two", "three"}}},
	} {
		t.Setenv("WISP_SOCKET", c.socket)
		t.Setenv("WISP_REMOTE", c.remote)
		got, err := service.UserTarget()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got.Unix != c.want.Unix || got.Pipe != c.want.Pipe || got.URL != c.want.URL || got.Pin != c.want.Pin ||
			!slices.Equal(got.Tokens, c.want.Tokens) {
			t.Errorf("%s: UserTarget() = %+v, want %+v", c.name, got, c.want)
		}
	}
}
