package httpapi_test

import (
	"context"
	"net"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi/local"
)

func testListener(t *testing.T) (net.Listener, client.Target, func(context.Context) (net.Conn, error)) {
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
	dial := func(ctx context.Context) (net.Conn, error) { return local.DialPipe(ctx, name) }
	return l, client.Target{Pipe: name}, dial
}
