package client_test

import (
	"net"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi/local"
)

// testListener listens on a fresh named pipe.
func testListener(t *testing.T) (net.Listener, client.Target) {
	t.Helper()
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	name := "wisp-test-" + string(id[2:])
	l, err := local.ListenPipe(name, local.ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l, client.Target{Pipe: name}
}
