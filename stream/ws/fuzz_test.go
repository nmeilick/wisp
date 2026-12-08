package ws

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

// clientFrame encodes one masked client frame.
func clientFrame(opcode byte, fin bool, payload []byte) []byte {
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	out := []byte{b0}
	switch n := len(payload); {
	case n < 126:
		out = append(out, 0x80|byte(n))
	default:
		out = append(out, 0x80|126, byte(n>>8), byte(n))
	}
	mask := []byte{1, 2, 3, 4}
	out = append(out, mask...)
	for i, c := range payload {
		out = append(out, c^mask[i%4])
	}
	return out
}

// FuzzServerFrames sends raw bytes after a WebSocket handshake to a server reading wisp messages: every message read
// stays within the limit, and the server's read ends when the client goes away.
func FuzzServerFrames(f *testing.F) {
	const limit = 64
	type result struct {
		longest int
		err     error
	}
	results := make(chan result, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Accept(w, r, AcceptOptions{MaxFrameBytes: limit})
		if err != nil {
			results <- result{err: err}
			return
		}
		var res result
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		for {
			m, err := c.ReadFrame(ctx)
			if err != nil {
				res.err = err
				break
			}
			res.longest = max(res.longest, len(m.Data))
		}
		results <- res
	}))
	f.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")

	f.Add(append(clientFrame(1, true, []byte(`{"type":"ping","id":1}`)), clientFrame(2, true, []byte{1, 'x'})...))
	f.Add(append(append(clientFrame(1, false, []byte("ab")), clientFrame(9, true, []byte("p"))...), clientFrame(0, true, []byte("cd"))...))
	f.Add(clientFrame(2, true, make([]byte, 200)))
	f.Add(clientFrame(8, true, []byte{0x03, 0xe8, 'b', 'y', 'e'}))
	f.Fuzz(func(t *testing.T, data []byte) {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		req := "GET /s HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Protocol: " +
			Subprotocol + "\r\n\r\n"
		if _, err := conn.Write([]byte(req)); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("handshake: %v", err)
		}
		_, _ = conn.Write(data)
		_ = conn.(*net.TCPConn).CloseWrite()
		select {
		case res := <-results:
			if res.longest > limit {
				t.Fatalf("read a message of %d bytes past the limit of %d", res.longest, limit)
			}
			if res.err == nil {
				t.Fatal("the read loop ended without an error")
			}
			if ae, ok := res.err.(*api.Error); ok && ae.Code != api.CodeTooLarge {
				t.Fatalf("read error %v", res.err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the server's read did not end after the client went away")
		}
	})
}
