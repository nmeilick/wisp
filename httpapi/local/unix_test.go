//go:build linux || darwin

package local

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wisp-lt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestListenUnixChecksPeers(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "run", "api.sock")
	l, err := ListenUnix(path, ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(filepath.Dir(path)); fi.Mode().Perm() != 0o700 {
		t.Errorf("directory mode %v", fi.Mode().Perm())
	}
	go func() {
		if c, err := net.Dial("unix", path); err == nil {
			defer c.Close()
			_, _ = c.Write([]byte("x"))
			time.Sleep(time.Second)
		}
	}()
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if p := c.(PeerConn).Peer(); p.UID != os.Getuid() || p.PID <= 0 {
		t.Errorf("peer = %+v", p)
	}

	// A peer the check refuses is closed before the server sees it.
	refusing, err := ListenUnix(filepath.Join(dir, "other.sock"), ListenOptions{Allow: func(p Peer) error {
		return peerErr("uid %d", p.UID)
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer refusing.Close()
	go func() { _, _ = refusing.Accept() }()
	rc, err := net.Dial("unix", filepath.Join(dir, "other.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	_ = rc.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := rc.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("refused peer read %v, want EOF", err)
	}
}

func TestListenUnixStaleSocket(t *testing.T) {
	path := filepath.Join(shortDir(t), "api.sock")
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ListenUnix(path, ListenOptions{}); !errors.Is(err, ErrInUse) {
		t.Errorf("listening next to a live server: %v", err)
	}
	old.SetUnlinkOnClose(false)
	old.Close()
	if _, err := ListenUnix(path, ListenOptions{}); !errors.Is(err, ErrStale) {
		t.Errorf("stale socket without RemoveStale: %v", err)
	}
	l, err := ListenUnix(path, ListenOptions{RemoveStale: true})
	if err != nil {
		t.Fatalf("stale socket with RemoveStale: %v", err)
	}
	l.Close()
}
