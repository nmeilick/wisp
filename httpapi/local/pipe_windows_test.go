package local

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nmeilick/wisp/api"
)

func pipeName(t *testing.T) string {
	id, err := api.NewID(api.KindClient, nil)
	if err != nil {
		t.Fatal(err)
	}
	return "wisp-local-test-" + string(id[2:])
}

func TestPipe(t *testing.T) {
	name := pipeName(t)
	l, err := ListenPipe(name, ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := ListenPipe(name, ListenOptions{}); !errors.Is(err, ErrInUse) {
		t.Errorf("second listener on the same pipe: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	accepted := make(chan PeerConn, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			t.Error(err)
			close(accepted)
			return
		}
		accepted <- c.(PeerConn)
	}()
	c, err := DialPipe(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sc := <-accepted
	if sc == nil {
		t.FailNow()
	}
	defer sc.Close()
	sid, _ := currentSID()
	if p := sc.Peer(); p.SID != sid || p.PID != os.Getpid() {
		t.Errorf("peer = %+v, want sid %s pid %d", p, sid, os.Getpid())
	}
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(sc, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q %v", buf, err)
	}
	_ = sc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if _, err := sc.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("read past the deadline: %v", err)
	}
	_ = sc.SetReadDeadline(time.Time{})
	if _, err := c.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(sc, buf); err != nil || string(buf) != "pong" {
		t.Fatalf("read after the deadline was cleared: %q %v", buf, err)
	}
	sc.Close()
	if _, err := c.Read(buf); err != io.EOF {
		t.Errorf("read after the server closed: %v", err)
	}
}

func TestPipeRefusedPeer(t *testing.T) {
	name := pipeName(t)
	l, err := ListenPipe(name, ListenOptions{Allow: func(p Peer) error { return peerErr("sid %s", p.SID) }})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() { _, _ = l.Accept() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := DialPipe(ctx, name)
	if err != nil {
		return // the server dropped the client before the dial could identify it
	}
	defer c.Close()
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("refused client read %v, want EOF", err)
	}
}

func TestPipeListenerClose(t *testing.T) {
	l, err := ListenPipe(pipeName(t), ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	l.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Error("accept after close returned a connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accept did not return after close")
	}
}

// A failure to create the next pipe instance neither drops the client just accepted nor stops the listener: it
// tries again and serves the next client.
func TestPipeSurvivesCreateFailure(t *testing.T) {
	name := pipeName(t)
	l, err := ListenPipe(name, ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	pl := l.(*pipeListener)
	fails := 2
	pl.create = func(path string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) {
		if fails > 0 { // only the Accept goroutine calls create
			fails--
			return windows.InvalidHandle, windows.ERROR_NO_SYSTEM_RESOURCES
		}
		return createPipe(path, sa, first)
	}
	accepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				close(accepted)
				return
			}
			accepted <- c
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := range 2 {
		c, err := DialPipe(ctx, name)
		if err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
		defer c.Close()
		sc, ok := <-accepted
		if !ok {
			t.Fatalf("the listener stopped before client %d", i)
		}
		defer sc.Close()
		if _, err := c.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 1)
		if _, err := io.ReadFull(sc, buf); err != nil {
			t.Fatalf("client %d: %v", i, err)
		}
	}
}

func TestPipeOwnerIsServerUser(t *testing.T) {
	name := pipeName(t)
	l, err := ListenPipe(name, ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if c, err := l.Accept(); err == nil {
			defer c.Close()
			_, _ = c.Read(make([]byte, 1))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := DialPipe(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sid, _ := currentSID()
	level, _ := tokenIntegrity(windows.GetCurrentProcessToken())
	if p := c.(PeerConn).Peer(); p.SID != sid || p.PID != os.Getpid() || p.Integrity != level {
		t.Errorf("server peer = %+v, want sid %s pid %d integrity 0x%x", p, sid, os.Getpid(), level)
	}
}

// TestPipeIntegrity checks both directions of the integrity rule: a client below the server's level cannot
// connect, and a client refuses a pipe labelled below medium, as a sandboxed process of the same user would create.
func TestPipeIntegrity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	name := pipeName(t)
	l, err := ListenPipe(name, ListenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	if err := asLowIntegrity(t, func() error {
		c, err := DialPipe(ctx, name)
		if err == nil {
			c.Close()
		}
		return err
	}); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("a low-integrity client opening a medium-labelled pipe: %v, want access denied", err)
	}

	// A pipe labelled low lets the low client open it; the server's own check must refuse it then.
	level, _ := tokenIntegrity(windows.GetCurrentProcessToken())
	open := pipeName(t)
	allowed := make(chan Peer, 1)
	logs := &syncBuffer{}
	ol, err := listenPipe(open, ListenOptions{Allow: func(p Peer) error { allowed <- p; return nil },
		Logger: slog.New(slog.NewTextHandler(logs, nil))}, 0x1000, level)
	if err != nil {
		t.Fatal(err)
	}
	defer ol.Close()
	go func() {
		if c, err := ol.Accept(); err == nil {
			c.Close()
		}
	}()
	// The client holds its end open while the server identifies it: DialPipe would refuse the low pipe itself and
	// hang up, racing the server's check.
	var hc windows.Handle
	if err := asLowIntegrity(t, func() error {
		p, _ := windows.UTF16PtrFromString(PipePath(open))
		var err error
		hc, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		return err
	}); err != nil {
		t.Fatalf("a low-integrity client opening a low-labelled pipe: %v", err)
	}
	defer windows.CloseHandle(hc)
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), "integrity level"); {
		if time.Now().After(deadline) {
			t.Fatalf("the server did not refuse the low-integrity client; log: %s", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case p := <-allowed:
		t.Errorf("the server handed a low-integrity client to Allow: %+v", p)
	default:
	}

	sid, _ := currentSID()
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;;GA;;;" + sid + ")S:(ML;;NW;;;LW)")
	if err != nil {
		t.Fatal(err)
	}
	low := pipeName(t)
	h, err := createPipe(PipePath(low), &windows.SecurityAttributes{
		Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	if c, err := DialPipe(ctx, low); err == nil || !errors.Is(err, ErrPeer) {
		if c != nil {
			c.Close()
		}
		t.Errorf("dialing a low-integrity pipe: %v", err)
	}
}

// asLowIntegrity runs fn on a thread that impersonates the current user at low integrity.
func asLowIntegrity(t *testing.T, fn func() error) error {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatal(err)
	}
	defer tok.Close()
	var dup windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.TOKEN_ALL_ACCESS, nil, windows.SecurityImpersonation,
		windows.TokenImpersonation, &dup); err != nil {
		t.Fatal(err)
	}
	defer dup.Close()
	lowSID, err := windows.StringToSid("S-1-16-4096")
	if err != nil {
		t.Fatal(err)
	}
	tml := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: lowSID, Attributes: windows.SE_GROUP_INTEGRITY}}
	if err := windows.SetTokenInformation(dup, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&tml)), tml.Size()); err != nil {
		t.Fatal(err)
	}
	if err := windows.SetThreadToken(nil, dup); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := windows.RevertToSelf(); err != nil {
			panic(err) // the thread must not go back to the pool impersonating
		}
	}()
	return fn()
}

// syncBuffer is a bytes.Buffer safe for a logger and a test reading it at once.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestServerLevel(t *testing.T) {
	const low, medium, high = 0x1000, 0x2000, 0x3000
	cases := []struct {
		pipe, own  uint32
		allowLower bool
		want       error
	}{
		{medium, medium, false, nil},
		{high, medium, false, nil},
		{medium, high, false, ErrLowerServer}, // a normal process before an elevated server: the opt-in would help
		{medium, high, true, nil},             // opted in: an elevated client of a normal server
		{low, high, true, ErrLowPipe},         // never below medium
		{low, medium, false, ErrLowPipe},      // a sandboxed squatter: the opt-in would not help
		{low, low, false, nil},
	}
	for _, c := range cases {
		if got := serverLevel(c.pipe, c.own, c.allowLower); got != c.want {
			t.Errorf("pipe 0x%x, client 0x%x, allowLower %v: got %v, want %v", c.pipe, c.own, c.allowLower, got, c.want)
		}
	}
}
