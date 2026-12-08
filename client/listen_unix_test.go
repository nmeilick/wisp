//go:build !windows

package client_test

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi/local"
)

// testListener listens on a unix socket under /tmp, whose paths stay short enough on macOS.
func testListener(t *testing.T) (net.Listener, client.Target) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wisp-ct")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s", "api.sock")
	l, err := local.ListenUnix(path, local.ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l, client.Target{Unix: path}
}
