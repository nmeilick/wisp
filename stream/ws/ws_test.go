package ws

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// echoBackend sends one output frame, echoes typed input back as output, and ends on close.
type echoBackend struct {
	out chan api.Frame
}

func (b *echoBackend) Ready() api.Ready { return api.Ready{Client: "_cabcdefghijklmnop"} }

func (b *echoBackend) Recv(ctx context.Context) (api.Frame, error) {
	select {
	case f := <-b.out:
		return f, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *echoBackend) Send(ctx context.Context, f api.Frame) error {
	switch f := f.(type) {
	case api.Input:
		b.out <- api.Output{Data: append([]byte(nil), f.Data...)}
	case api.Close:
		b.out <- api.End{Reason: api.EndClosed}
	}
	return nil
}

func (b *echoBackend) Close(context.Context) error { return nil }

func TestWebSocketStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	creds := make(chan string, 1)
	served := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cred, _ := Credential(r)
		creds <- cred
		c, err := Accept(w, r, AcceptOptions{MaxFrameBytes: 64})
		if err != nil {
			served <- err
			return
		}
		b := &echoBackend{out: make(chan api.Frame, 8)}
		b.out <- api.Output{Data: []byte("hello")}
		served <- stream.Serve(r.Context(), c, api.StreamAttach, b, stream.ServeOptions{})
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/sessions/dev/attach"

	conn, _, err := Dial(ctx, url, DialOptions{Credential: "wtk_secret", MaxFrameBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-creds; got != "wtk_secret" {
		t.Fatalf("credential %q", got)
	}
	cl, err := stream.Dial(ctx, conn, nil, stream.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cl.Ready().Client != "_cabcdefghijklmnop" {
		t.Fatalf("ready %+v", cl.Ready())
	}
	f, err := cl.Recv(ctx)
	if o, ok := f.(api.Output); err != nil || !ok || string(o.Data) != "hello" {
		t.Fatalf("got %v %#v", err, f)
	}
	if err := cl.Send(ctx, api.Input{Data: []byte("ls")}); err != nil {
		t.Fatal(err)
	}
	if f, err := cl.Recv(ctx); err != nil || !bytes.Equal(f.(api.Output).Data, []byte("ls")) {
		t.Fatalf("echo: %v %#v", err, f)
	}
	if err := conn.WriteFrame(ctx, stream.Message{Data: make([]byte, 65), Binary: true}); !errors.Is(err, &api.Error{Code: api.CodeTooLarge}) {
		t.Fatalf("oversize write: %v", err)
	}
	if err := cl.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-served; err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

func TestWebSocketLimits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Without the subprotocol, Accept leaves the answer to the caller.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	if _, err := Accept(rec, req, AcceptOptions{}); api.AsError(err).Code != api.CodeBadRequest || rec.Body.Len() != 0 {
		t.Fatalf("Accept without the subprotocol: %v, body %q", err, rec.Body)
	}

	// A message over the server's read limit fails the server's read with too_large.
	readErr := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{MaxFrameBytes: 16})
		if err != nil {
			readErr <- err
			return
		}
		_, err = c.ReadFrame(r.Context())
		readErr <- err
		c.Close()
	}))
	defer srv.Close()
	conn, _, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteFrame(ctx, stream.Message{Data: make([]byte, 100)}); err != nil {
		t.Fatal(err)
	}
	if err := <-readErr; !errors.Is(err, &api.Error{Code: api.CodeTooLarge}) {
		t.Fatalf("server read: %v", err)
	}

	// A refused handshake with a wisp error body fails with that error.
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"class":"not_found","code":"no_session","message":"no session dev"}}`))
	}))
	defer refuse.Close()
	if _, _, err := Dial(ctx, "ws"+strings.TrimPrefix(refuse.URL, "http"), DialOptions{}); !errors.Is(err, &api.Error{Code: api.CodeNoSession}) {
		t.Fatalf("refused dial: %v", err)
	}
}
