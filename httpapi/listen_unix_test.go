//go:build !windows

package httpapi_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi/local"
)

func testListener(t *testing.T) (net.Listener, client.Target, func(context.Context) (net.Conn, error)) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "wisp-ht")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "api.sock")
	l, err := local.ListenUnix(path, local.ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}
	return l, client.Target{Unix: path}, dial
}
