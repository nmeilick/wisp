package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const pipePrefix = `\\.\pipe\`

// PipePath returns the full path of a named pipe: name itself when it already starts with \\.\pipe\, else name
// under that prefix.
func PipePath(name string) string {
	if strings.HasPrefix(name, pipePrefix) {
		return name
	}
	return pipePrefix + name
}

// ListenUnix fails on Windows, where peers of unix sockets cannot be identified; use [ListenPipe].
func ListenUnix(path string, o ListenOptions) (net.Listener, error) {
	return nil, errors.New("local: unix sockets cannot check their peers on Windows; use a named pipe")
}

// DialUnix connects to a unix socket. Windows cannot identify the server, so it is not checked.
func DialUnix(ctx context.Context, path string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", path)
}

// ListenPipe listens on a named pipe (see [PipePath]). The pipe is created with the current user as its owner, a
// protected DACL that grants access only to that user, a mandatory label at the server's integrity level that keeps
// lower-integrity processes from opening it for writing, FILE_FLAG_FIRST_PIPE_INSTANCE so a name another process
// already owns fails with [ErrInUse] instead of sharing it, and PIPE_REJECT_REMOTE_CLIENTS.
//
// Every client's user and integrity level are read from an identification-level impersonation of the client. A
// client below the server's integrity level is always refused, whatever o.Allow says, so an elevated server never
// serves a non-elevated process of its user (which would bypass UAC); then o.Allow checks the peer.
func ListenPipe(name string, o ListenOptions) (net.Listener, error) {
	level, err := tokenIntegrity(windows.GetCurrentProcessToken())
	if err != nil {
		return nil, err
	}
	return listenPipe(name, o, level, level)
}

// listenPipe is ListenPipe with the pipe's label and the level clients must reach given apart, so tests can open the
// pipe to low-integrity clients and see the server-side check refuse them.
func listenPipe(name string, o ListenOptions, label, level uint32) (net.Listener, error) {
	sid, err := currentSID()
	if err != nil {
		return nil, err
	}
	// The owner is set explicitly, because an elevated token would otherwise make Administrators the owner, and
	// clients identify the server by the pipe's owner and label.
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;;GA;;;%s)S:(ML;;NW;;;S-1-16-%d)", sid, sid, label))
	if err != nil {
		return nil, fmt.Errorf("local: building the pipe's security descriptor: %w", err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	path := PipePath(name)
	h, err := createPipe(path, sa, true)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, fmt.Errorf("%w: %s", ErrInUse, path)
		}
		return nil, fmt.Errorf("local: creating pipe %s: %w", path, err)
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	allow := o.Allow
	if allow == nil {
		allow = func(p Peer) error {
			if p.SID != sid {
				return peerErr("sid %s", p.SID)
			}
			return nil
		}
	}
	return &pipeListener{path: path, sa: sa, allow: allow, level: level, log: loggerOr(o.Logger), next: h, ev: ev,
		create: createPipe, done: make(chan struct{}),
		impersonate: windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")}, nil
}

func createPipe(path string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	flags := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		flags |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	mode := uint32(windows.PIPE_TYPE_BYTE | windows.PIPE_READMODE_BYTE | windows.PIPE_REJECT_REMOTE_CLIENTS)
	return windows.CreateNamedPipe(p, flags, mode, windows.PIPE_UNLIMITED_INSTANCES, 64<<10, 64<<10, 0, sa)
}

type pipeListener struct {
	path  string
	sa    *windows.SecurityAttributes
	allow AllowFunc
	level uint32 // the server's integrity level; clients below it are refused

	impersonate *windows.LazyProc // ImpersonateNamedPipeClient, which golang.org/x/sys/windows does not wrap
	log         *slog.Logger
	create      func(path string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) // createPipe
	done        chan struct{}                                                                         // closed by Close
	ev          windows.Handle
	o           windows.Overlapped // the pending ConnectNamedPipe; kept off the stack, which may move while the kernel holds it

	acceptMu sync.Mutex     // one Accept at a time; Close waits for it
	mu       sync.Mutex     // guards next against Close canceling a handle Accept already handed out
	next     windows.Handle // the instance waiting for the next client; InvalidHandle while none could be created
	closed   atomic.Bool
}

// Bounds of the wait between attempts to create a pipe instance after a failure.
const (
	minCreateRetry = 10 * time.Millisecond
	maxCreateRetry = time.Second
)

// Accept waits for the next client whose user passes the check.
func (l *pipeListener) Accept() (net.Conn, error) {
	l.acceptMu.Lock()
	defer l.acceptMu.Unlock()
	retry := minCreateRetry
	for {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		l.mu.Lock()
		h := l.next
		l.mu.Unlock()
		if h == windows.InvalidHandle {
			// Creating the instance failed after the last client (handle or memory exhaustion, for example); the
			// server waits and tries again rather than stop for good.
			nh, err := l.create(l.path, l.sa, false)
			if err != nil {
				l.log.Warn("creating a pipe instance failed; trying again", "err", err, "in", retry)
				select {
				case <-l.done:
				case <-time.After(retry):
				}
				retry = min(retry*2, maxCreateRetry)
				continue
			}
			retry = minCreateRetry
			l.mu.Lock()
			if l.closed.Load() {
				l.mu.Unlock()
				_ = windows.CloseHandle(nh)
				return nil, net.ErrClosed
			}
			l.next = nh
			l.mu.Unlock()
			continue
		}
		l.o = windows.Overlapped{HEvent: l.ev}
		err := windows.ConnectNamedPipe(h, &l.o)
		if errors.Is(err, windows.ERROR_IO_PENDING) {
			if l.closed.Load() {
				_ = windows.CancelIoEx(h, &l.o)
			}
			var n uint32
			err = windows.GetOverlappedResult(h, &l.o, &n, true)
		}
		if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			err = nil
		}
		if err != nil {
			if l.closed.Load() {
				return nil, net.ErrClosed
			}
			// The client connected and left already, or its connection failed; the instance waits for the next
			// one, so one bad client never stops the server.
			l.log.Debug("a pipe client failed to connect", "err", err)
			_ = windows.DisconnectNamedPipe(h)
			continue
		}
		nh, err := l.create(l.path, l.sa, false)
		if err != nil {
			// This client is still served; the next Accept creates the instance for the one after it.
			l.log.Warn("creating the next pipe instance failed", "err", err)
			nh = windows.InvalidHandle
		}
		l.mu.Lock()
		if l.closed.Load() {
			l.next = windows.InvalidHandle // h; Close must not close it a second time
			l.mu.Unlock()
			if nh != windows.InvalidHandle {
				_ = windows.CloseHandle(nh)
			}
			_ = windows.CloseHandle(h)
			return nil, net.ErrClosed
		}
		l.next = nh
		l.mu.Unlock()

		p, err := clientPeer(h, l.impersonate)
		if err == nil && p.Integrity < l.level {
			err = peerErr("integrity level 0x%x is below the server's 0x%x", p.Integrity, l.level)
		}
		if err == nil {
			err = l.allow(p)
		}
		if err != nil {
			l.log.Warn("refused a pipe client", "peer", p.String(), "err", err)
			_ = windows.DisconnectNamedPipe(h)
			_ = windows.CloseHandle(h)
			continue
		}
		c, err := newPipeConn(h, p, l.path)
		if err != nil {
			_ = windows.CloseHandle(h)
			return nil, err
		}
		return c, nil
	}
}

// Close stops listening; a blocked Accept returns net.ErrClosed. Connections already accepted stay open.
func (l *pipeListener) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	close(l.done)
	l.mu.Lock()
	if l.next != windows.InvalidHandle {
		_ = windows.CancelIoEx(l.next, nil)
	}
	l.mu.Unlock()
	l.acceptMu.Lock()
	defer l.acceptMu.Unlock()
	if l.next != windows.InvalidHandle {
		_ = windows.CloseHandle(l.next)
	}
	_ = windows.CloseHandle(l.ev)
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.path) }

// DialPipe connects to a named pipe (see [PipePath]) with the default options; see [DialPipeWith].
func DialPipe(ctx context.Context, name string) (net.Conn, error) {
	return DialPipeWith(ctx, name, DialOptions{})
}

// DialPipeWith connects to a named pipe (see [PipePath]), waiting while every instance is busy until ctx ends. It
// asks for identification-level impersonation only. It refuses a pipe whose owner is a different user, and a pipe
// whose mandatory label is below the client's own integrity level, so neither another user nor a lower-integrity
// process of the same user (a sandboxed one, or a normal one that took the name before an elevated server started)
// can pose as the server. o.AllowLowerServer relaxes the level rule for elevated clients.
func DialPipeWith(ctx context.Context, name string, o DialOptions) (net.Conn, error) {
	path := PipePath(name)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	var h windows.Handle
	for {
		h, err = windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil, &net.OpError{Op: "dial", Net: "pipe", Addr: pipeAddr(path), Err: err}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	peer, err := serverPeer(h)
	if err == nil {
		err = checkServer(peer, o)
	}
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	c, err := newPipeConn(h, peer, path)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return c, nil
}

// checkServer accepts a pipe owned by the current user whose label passes serverLevel.
func checkServer(p Peer, o DialOptions) error {
	sid, err := currentSID()
	if err != nil {
		return err
	}
	if p.SID != sid {
		return peerErr("the pipe belongs to %s", p.SID)
	}
	own, err := tokenIntegrity(windows.GetCurrentProcessToken())
	if err != nil {
		return err
	}
	if err := serverLevel(p.Integrity, own, o.AllowLowerServer); err != nil {
		return fmt.Errorf("%w: the pipe's level is 0x%x, this client's 0x%x", err, p.Integrity, own)
	}
	return nil
}

// serverLevel decides whether a client at level own may trust a pipe labelled at level pipe: at least its own level,
// or with allowLower at least medium, never below. A refusal is ErrLowerServer when allowLower would accept the
// pipe, else ErrLowPipe.
func serverLevel(pipe, own uint32, allowLower bool) error {
	switch {
	case pipe >= own:
		return nil
	case pipe >= integrityMedium && allowLower:
		return nil
	case pipe >= integrityMedium:
		return ErrLowerServer
	default:
		return ErrLowPipe
	}
}

// Mandatory integrity levels, as the RIDs of their label SIDs (S-1-16-RID).
const (
	integrityMedium = 0x2000

	systemMandatoryLabelACEType = 0x11 // SYSTEM_MANDATORY_LABEL_ACE_TYPE
)

// tokenIntegrity returns the integrity level of a token.
func tokenIntegrity(t windows.Token) (uint32, error) {
	var n uint32
	_ = windows.GetTokenInformation(t, windows.TokenIntegrityLevel, nil, 0, &n)
	if n == 0 {
		return 0, errors.New("local: the token has no integrity level")
	}
	buf := make([]byte, n)
	if err := windows.GetTokenInformation(t, windows.TokenIntegrityLevel, &buf[0], n, &n); err != nil {
		return 0, fmt.Errorf("local: reading a token's integrity level: %w", err)
	}
	return sidRID((*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf[0])).Label.Sid), nil
}

func sidRID(s *windows.SID) uint32 {
	if s == nil || s.SubAuthorityCount() == 0 {
		return 0
	}
	return s.SubAuthority(uint32(s.SubAuthorityCount() - 1))
}

func currentSID() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("local: reading the current user: %w", err)
	}
	return u.User.Sid.String(), nil
}

// serverPeer identifies a pipe's server from the client end: its process ID, and the owner and mandatory label of
// the pipe, which the server sets to its user and level (see ListenPipe); a client cannot impersonate its server.
func serverPeer(h windows.Handle) (Peer, error) {
	p := Peer{UID: -1}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return p, fmt.Errorf("local: reading the pipe server's process: %w", err)
	}
	p.PID = int(pid)
	var err error
	p.SID, p.Integrity, err = pipeOwner(h)
	return p, err
}

// clientPeer identifies a pipe server's client: its process ID, and its user and integrity level from an
// impersonation of it.
func clientPeer(h windows.Handle, impersonate *windows.LazyProc) (Peer, error) {
	p := Peer{UID: -1}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(h, &pid); err != nil {
		return p, fmt.Errorf("local: reading the pipe client's process: %w", err)
	}
	p.PID = int(pid)
	var err error
	p.SID, p.Integrity, err = clientIdentity(h, impersonate)
	return p, err
}

// pipeOwner reads the owner SID and the mandatory label's level of a pipe. A pipe without a label counts as medium,
// the level Windows gives unlabeled objects.
func pipeOwner(h windows.Handle) (string, uint32, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION)
	if err != nil {
		return "", 0, fmt.Errorf("local: reading the pipe's owner: %w", err)
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return "", 0, fmt.Errorf("local: the pipe has no owner: %v", err)
	}
	level := uint32(integrityMedium)
	if sacl, _, err := sd.SACL(); err == nil && sacl != nil {
		for i := uint32(0); i < uint32(sacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if windows.GetAce(sacl, i, &ace) != nil || ace.Header.AceType != systemMandatoryLabelACEType ||
				ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
				continue // an inherit-only label applies to children, not to the pipe
			}
			level = sidRID((*windows.SID)(unsafe.Pointer(&ace.SidStart)))
			break
		}
	}
	return owner.String(), level, nil
}

// clientIdentity impersonates the pipe's client on a locked thread of its own, reads the user and integrity level
// of the thread token, and reverts. Should reverting fail, the goroutine ends with its thread still locked, so the
// runtime discards the thread instead of running other code under the client's identity.
//
// OpenThreadToken runs with openAsSelf, so the access check on the client's token object uses the server's own
// token: at identification level the impersonated token could not open anything. A client at the server's level
// passes, since the token's DACL grants its user and the server is that user. An elevated client of a non-elevated
// server may not: its token object's DACL likely grants Administrators, which the server holds only for denial, so
// the open fails. This was not verified (the test machine has no administrator account); either way, any failure
// here refuses the client, never allows it.
func clientIdentity(h windows.Handle, impersonate *windows.LazyProc) (string, uint32, error) {
	type result struct {
		sid   string
		level uint32
		err   error
	}
	done := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		if r, _, e := impersonate.Call(uintptr(h)); r == 0 {
			runtime.UnlockOSThread()
			done <- result{err: fmt.Errorf("local: impersonating the pipe client: %w", e)}
			return
		}
		var tok windows.Token
		err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &tok)
		if rerr := windows.RevertToSelf(); rerr != nil {
			if err == nil {
				tok.Close()
			}
			done <- result{err: fmt.Errorf("local: reverting the pipe client's impersonation: %w", rerr)}
			return
		}
		runtime.UnlockOSThread()
		if err != nil {
			done <- result{err: fmt.Errorf("local: opening the pipe client's token: %w", err)}
			return
		}
		defer tok.Close()
		u, err := tok.GetTokenUser()
		if err != nil {
			done <- result{err: fmt.Errorf("local: reading the pipe client's user: %w", err)}
			return
		}
		level, err := tokenIntegrity(tok)
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{sid: u.User.Sid.String(), level: level}
	}()
	r := <-done
	return r.sid, r.level, r.err
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

// pipeConn is a net.Conn over an overlapped pipe handle. Each read or write blocks its goroutine's thread in
// GetOverlappedResult; deadlines and Close cancel the pending operation with CancelIoEx.
type pipeConn struct {
	h      windows.Handle
	peer   Peer
	addr   pipeAddr
	closed atomic.Bool
	rd, wr pipeOp
	once   sync.Once
}

type pipeOp struct {
	mu sync.Mutex // one operation at a time
	ev windows.Handle
	o  windows.Overlapped

	dmu     sync.Mutex
	timer   *time.Timer
	gen     uint64 // counts deadline changes, so a timer that fired before a change does nothing
	expired atomic.Bool
}

func newPipeConn(h windows.Handle, p Peer, path string) (*pipeConn, error) {
	c := &pipeConn{h: h, peer: p, addr: pipeAddr(path)}
	for _, op := range []*pipeOp{&c.rd, &c.wr} {
		ev, err := windows.CreateEvent(nil, 1, 0, nil)
		if err != nil {
			if c.rd.ev != 0 {
				_ = windows.CloseHandle(c.rd.ev)
			}
			return nil, err
		}
		op.ev = ev
	}
	return c, nil
}

func (c *pipeConn) Peer() Peer { return c.peer }

func (c *pipeConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for {
		n, err := c.do(&c.rd, b, false)
		if n > 0 || err != nil {
			return n, err
		}
	}
}

func (c *pipeConn) Write(b []byte) (int, error) {
	done := 0
	for done < len(b) {
		n, err := c.do(&c.wr, b[done:], true)
		done += n
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func (c *pipeConn) do(op *pipeOp, b []byte, write bool) (int, error) {
	op.mu.Lock()
	defer op.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if op.expired.Load() {
		return 0, os.ErrDeadlineExceeded
	}
	op.o = windows.Overlapped{HEvent: op.ev}
	var n uint32
	var err error
	if write {
		err = windows.WriteFile(c.h, b, &n, &op.o)
	} else {
		err = windows.ReadFile(c.h, b, &n, &op.o)
	}
	if err == nil || errors.Is(err, windows.ERROR_IO_PENDING) {
		// Close and deadlines set their flag before they cancel, so an operation issued after their cancel sees the
		// flag here and cancels itself.
		if errors.Is(err, windows.ERROR_IO_PENDING) && (c.closed.Load() || op.expired.Load()) {
			_ = windows.CancelIoEx(c.h, &op.o)
		}
		err = windows.GetOverlappedResult(c.h, &op.o, &n, true)
	}
	if err != nil {
		switch {
		case errors.Is(err, windows.ERROR_OPERATION_ABORTED) && c.closed.Load():
			err = net.ErrClosed
		case errors.Is(err, windows.ERROR_OPERATION_ABORTED) && op.expired.Load():
			err = os.ErrDeadlineExceeded
		case errors.Is(err, windows.ERROR_BROKEN_PIPE), errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED),
			errors.Is(err, windows.ERROR_NO_DATA):
			if write {
				err = syscall.EPIPE
			} else {
				err = io.EOF
			}
		}
	}
	return int(n), err
}

func (c *pipeConn) Close() error {
	c.once.Do(func() {
		c.closed.Store(true)
		_ = windows.CancelIoEx(c.h, nil)
		for _, op := range []*pipeOp{&c.rd, &c.wr} {
			op.mu.Lock()
			op.dmu.Lock()
			if op.timer != nil {
				op.timer.Stop()
			}
			op.dmu.Unlock()
		}
		// Closing without DisconnectNamedPipe lets the peer read what is still buffered before it sees the end.
		_ = windows.CloseHandle(c.h)
		for _, op := range []*pipeOp{&c.rd, &c.wr} {
			_ = windows.CloseHandle(op.ev)
			op.mu.Unlock()
		}
	})
	return nil
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *pipeConn) SetDeadline(t time.Time) error {
	c.setDeadline(&c.rd, t)
	c.setDeadline(&c.wr, t)
	return nil
}

func (c *pipeConn) SetReadDeadline(t time.Time) error  { c.setDeadline(&c.rd, t); return nil }
func (c *pipeConn) SetWriteDeadline(t time.Time) error { c.setDeadline(&c.wr, t); return nil }

func (c *pipeConn) setDeadline(op *pipeOp, t time.Time) {
	op.dmu.Lock()
	defer op.dmu.Unlock()
	if op.timer != nil {
		op.timer.Stop()
		op.timer = nil
	}
	op.gen++
	op.expired.Store(false)
	if t.IsZero() || c.closed.Load() {
		return
	}
	if d := time.Until(t); d > 0 {
		gen := op.gen
		op.timer = time.AfterFunc(d, func() {
			op.dmu.Lock()
			defer op.dmu.Unlock()
			// Close sets closed before it takes dmu, so a canceled handle is never one the system has reused.
			if op.gen == gen && !c.closed.Load() {
				op.expired.Store(true)
				_ = windows.CancelIoEx(c.h, &op.o)
			}
		})
		return
	}
	op.expired.Store(true)
	_ = windows.CancelIoEx(c.h, &op.o)
}
