//go:build linux || darwin

package holder

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/pty"
)

const upgradeSupported = true

// Timeouts of a self-upgrade.
const (
	canaryTimeout = 30 * time.Second
	storeTimeout  = 10 * time.Second
)

// upgradeState is the holder's self-upgrade state.
type upgradeState struct {
	upgrades int
	// prevCopy is a copy of an earlier binary this image may run from (macOS fallback), removed after the next
	// successful upgrade.
	prevCopy string
	// handoff and inherited are set in an image started by a self-upgrade until its session is restored.
	handoff   *handoff
	inherited []*os.File
	// hostFiles are the files the host handed over (handoff.HostFDs), which its Restore takes over.
	hostFiles []*os.File
	restoreMu sync.Mutex
}

// handoff is what an image passes to its successor across execve, through a pipe whose read end the successor
// inherits. It holds descriptor numbers and small facts only; the session's state travels through the manager, or
// through StateFD.
type handoff struct {
	Listener int         `json:"listener"`
	PTY      pty.Handoff `json:"pty"`
	// HostFDs are the files the host hands over (Frozen.Files), such as a running file recording's, and HostNames
	// their names, which a restore without state uses as their paths.
	HostFDs   []int    `json:"host_fds,omitzero"`
	HostNames []string `json:"host_names,omitzero"`
	// ExeFD (Linux) is an O_PATH descriptor of the previous binary, ExePath (macOS) a private copy of it: the way
	// back when the new code fails to restore.
	ExeFD   int    `json:"exe_fd"`
	ExePath string `json:"exe_path,omitzero"`
	// StateFD holds the state when the manager keeps none (a memfd on Linux, an unlinked file on macOS); -1 when
	// the state is with the manager.
	StateFD int `json:"state_fd"`
	// Epoch is the epoch of the manager that asked for the upgrade.
	Epoch uint64 `json:"epoch"`
	// From is the version that started the upgrade.
	From    string    `json:"from,omitzero"`
	Started time.Time `json:"started"`
	// StopPending carries a SIGTERM that arrived during the upgrade: the new image stops the program once restored.
	StopPending bool `json:"stop_pending,omitzero"`
	// LockKept reports that Params.Lock is the lock at the exec (nil: open); handoffs without it leave the lock to
	// the state.
	LockKept bool `json:"lock_kept,omitzero"`
	// Fallback marks an exec back to the previous binary after the new one failed with Error.
	Fallback bool   `json:"fallback,omitzero"`
	Error    string `json:"error,omitzero"`
	// Params are the holder's params without spec and settings, for a restore without state.
	Params Params `json:"params"`
	// RingEnd, OutAcked, EvLast, and EvAcked keep output offsets and journal numbers growing when the state is
	// lost: the manager then sees a gap and missed entries instead of offsets and numbers it has seen before.
	RingEnd  uint64 `json:"ring_end"`
	OutAcked uint64 `json:"out_acked"`
	EvLast   uint64 `json:"ev_last"`
	EvAcked  uint64 `json:"ev_acked"`
}

// upgrade replaces the holder's code with the binary at path, keeping the process, the PTY, the program, and the
// endpoint. It returns only when the upgrade did not happen; the old code then keeps serving.
func (h *Holder) upgrade(ctx context.Context, cc *ctlConn, path string) error {
	fr, ok := h.host.(Freezer)
	rs, ok2 := h.factory().(Restorer)
	if !ok || !ok2 || rs == nil {
		return errUnsupported("this session cannot be carried across exec")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return api.Invalid("path", "%v", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return api.Invalid("path", "%s is not an executable file", path)
	}
	// The manager keeps the state in memory when it can, so no session state reaches a disk; a manager that dies
	// during the upgrade then takes the screen and scrollback with it. Without one, a memfd or unlinked file does.
	store := proto.Has(cc.features, proto.FeatureStateStore)
	if !store && h.cfg.NoDiskState {
		return errUnsupported("the manager keeps no state and NoDiskState forbids a state file")
	}
	h.mu.Lock()
	if h.upgrading {
		h.mu.Unlock()
		return api.Errorf(api.CodeBusy, "an upgrade is already running")
	}
	h.upgrading = true
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.upgrading, h.frozen = false, false
		stop := h.stopPending
		h.stopPending = false
		h.notifyLocked()
		h.mu.Unlock()
		if stop {
			go h.stopForShutdown()
		}
		go h.revokePending()
	}()
	started := time.Now()

	snap, err := fr.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("snapshot: %w", err)
	}
	copyState, err := h.encodeState(snap, started)
	if err != nil {
		return api.Errorf(api.CodeInternal, "encoding the state: %v", err)
	}
	if err := runCanary(ctx, path, copyState); err != nil {
		return api.Errorf(api.CodeFailed, "%v", err)
	}

	frozen, err := fr.Freeze(ctx)
	if err != nil {
		return fmt.Errorf("freeze: %w", err)
	}
	h.mu.Lock()
	h.frozen = true
	h.mu.Unlock()
	thawed := false
	thaw := func() {
		if !thawed {
			thawed = true
			frozen.Thaw()
		}
	}
	defer thaw()
	state, err := h.encodeState(frozen.State, started)
	if err != nil {
		return api.Errorf(api.CodeInternal, "encoding the state: %v", err)
	}

	ho := handoff{PTY: frozen.Handoff, ExeFD: -1, StateFD: -1, From: h.cfg.Version, Started: started,
		Params: h.cfg.Params, RingEnd: h.ring.End()}
	for _, f := range frozen.Files {
		ho.HostFDs = append(ho.HostFDs, int(f.Fd()))
		ho.HostNames = append(ho.HostNames, f.Name())
	}
	ho.Params.Spec, ho.Params.Settings = specForHandoff(h.cfg.Spec), Settings{}
	h.mu.Lock()
	ho.OutAcked, ho.EvLast, ho.EvAcked = h.outAcked, h.jr.last(), h.evAcked
	h.mu.Unlock()
	var keep []*os.File
	defer func() {
		for _, f := range keep {
			f.Close()
		}
	}()
	if store {
		if err := cc.handState(ctx, state); err != nil {
			return api.Errorf(api.CodeUnavailable, "handing the state to the manager: %v", err)
		}
	} else {
		f, err := stateFile(state)
		if err != nil {
			return api.Errorf(api.CodeInternal, "state file: %v", err)
		}
		keep = append(keep, f)
		ho.StateFD = int(f.Fd())
	}
	exe, exePath, err := keepSelf()
	if err != nil {
		return api.Errorf(api.CodeInternal, "keeping the current binary: %v", err)
	}
	if exe != nil {
		keep = append(keep, exe)
		ho.ExeFD = int(exe.Fd())
	}
	ho.ExePath = exePath
	lf, err := listenerFile(h.ln)
	if err != nil {
		dropSelf(exePath)
		return api.Errorf(api.CodeInternal, "listener: %v", err)
	}
	keep = append(keep, lf)
	ho.Listener = int(lf.Fd())

	// No newer manager can take over from here on (hello refuses while upgrading), so this epoch is current.
	h.mu.Lock()
	current := h.ctl == cc
	ho.Epoch = h.epoch
	ho.StopPending = h.stopPending
	ho.Params.Lock, ho.LockKept = lockToWire(h.lock), true
	h.mu.Unlock()
	if !current {
		dropSelf(exePath)
		return api.Errorf(api.CodeUnavailable, "the manager connection ended during the upgrade")
	}
	err = execHandoff(path, ho, keep, h.cfg.signals, func() bool {
		// A stop that came after the handoff was written would be lost: the signals are ignored from here on.
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.stopPending && !ho.StopPending
	})
	dropSelf(exePath)
	return api.Errorf(api.CodeInternal, "exec %s: %v", path, err)
}

// maxHandoff keeps the handoff far below any pipe's capacity, so writing it before the exec never blocks.
const maxHandoff = 16 << 10

// execHandoff writes ho into a pipe and execs path in resume mode, keeping the files in keep, the PTY master, and
// the pipe's read end. abort, when set, is asked once the signals are held for the exec; true cancels it. The
// arguments name the way back to the previous binary, so a new image that cannot even read the handoff can return.
// It returns only on failure.
func execHandoff(path string, ho handoff, keep []*os.File, sg *signals, abort func() bool) error {
	data, err := api.Encode(ho)
	if err == nil && len(data) > maxHandoff {
		ho.Params.Spec = api.Spec{}
		data, err = api.Encode(ho)
	}
	if err == nil && len(data) > maxHandoff {
		// A lock with many tokens: the state's copy serves.
		ho.Params.Lock, ho.LockKept = nil, false
		data, err = api.Encode(ho)
	}
	if err != nil {
		return err
	}
	if len(data) > maxHandoff {
		// Writing it into the pipe could block with nobody reading, and the session frozen.
		return fmt.Errorf("the handoff is too large (%d bytes)", len(data))
	}
	argv := []string{path, HolderArg, modeResume, "", ""}
	if ho.ExeFD >= 0 || ho.ExePath != "" {
		argv[4] = exePathOf(&ho)
	}
	fds := make([]int, 0, len(keep)+1)
	if ho.PTY.Master >= 0 {
		fds = append(fds, ho.PTY.Master)
	}
	if ho.PTY.Hold != nil {
		fds = append(fds, *ho.PTY.Hold)
	}
	fds = append(fds, ho.HostFDs...)
	for _, f := range keep {
		fds = append(fds, int(f.Fd()))
	}
	err = execResume(argv, data, fds, sg, abort)
	// The files must outlive the exec: a finalizer would close their descriptors.
	runtime.KeepAlive(keep)
	return err
}

// execResume execs argv[0] with the handoff data on a pipe whose descriptor goes into argv[3], keeping fds open.
func execResume(argv []string, data []byte, fds []int, sg *signals, abort func() bool) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	if _, err := w.Write(data); err != nil {
		w.Close()
		return err
	}
	w.Close()
	argv[3] = strconv.Itoa(int(r.Fd()))
	if argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	sg.holdForExec()
	if abort != nil && abort() {
		sg.rearm()
		return errors.New("a stop arrived just before the exec")
	}
	err = pty.Exec(argv[0], argv, os.Environ(), append(fds, int(r.Fd())))
	sg.rearm()
	runtime.KeepAlive(r)
	return err
}

// specForHandoff keeps what a restore without state needs to describe the session, and leaves out the
// environment, which may hold secrets and is large.
func specForHandoff(s api.Spec) api.Spec {
	s.Program.Env = nil
	s.Alerts, s.Record, s.Lock = nil, nil, nil
	return s
}

// resumeMain runs in a new image right after execve: it rebuilds the holder from the handoff and serves managers.
// The session is restored once the state arrives, from StateFD or from the first manager that says hello. extra
// holds the way back to the previous binary and, after a return that could not use the handoff, "fallback". When
// the new image fails before the session is restored, it execs back to the previous binary.
func resumeMain(ctx context.Context, mc MainConfig, extra []string, fd int, sg *signals) error {
	back, rawFallback := "", false
	if len(extra) > 0 {
		back = extra[0]
	}
	if len(extra) > 1 && extra[1] == "fallback" {
		rawFallback = true
	}
	f := os.NewFile(uintptr(fd), "handoff")
	if f == nil {
		return fmt.Errorf("holder: no handoff descriptor %d", fd)
	}
	pty.CloseOnExec(fd, true)
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	f.Close()
	if err != nil {
		return fmt.Errorf("holder: reading the handoff: %w", err)
	}
	var ho handoff
	if err := api.DecodeLenient(data, &ho); err != nil {
		err = fmt.Errorf("holder: bad handoff: %w", err)
		if back != "" && !rawFallback {
			// The inherited descriptors are still open across exec: nothing here touched them.
			eerr := execResume([]string{back, HolderArg, modeResume, "", back, "fallback"}, data, nil, sg, nil)
			err = fmt.Errorf("%w; returning to the previous binary failed: %v", err, eerr)
		}
		return err
	}
	if rawFallback {
		ho.Fallback = true
		if ho.Error == "" {
			ho.Error = "the new binary could not read the handoff"
		}
	}
	var files, hostFiles []*os.File
	for _, fd := range []int{ho.Listener, ho.ExeFD, ho.StateFD} {
		if fd >= 0 {
			pty.CloseOnExec(fd, true)
			files = append(files, os.NewFile(uintptr(fd), "inherited"))
		}
	}
	if ho.PTY.Master >= 0 {
		// Inheritable only for the exec; nothing this image starts may get the session's terminal.
		pty.CloseOnExec(ho.PTY.Master, true)
	}
	if ho.PTY.Hold != nil {
		pty.CloseOnExec(*ho.PTY.Hold, true)
	}
	for i, fd := range ho.HostFDs {
		pty.CloseOnExec(fd, true)
		name := "host"
		if i < len(ho.HostNames) {
			name = ho.HostNames[i]
		}
		hostFiles = append(hostFiles, os.NewFile(uintptr(fd), name))
	}
	fail := func(err error) error {
		if !ho.Fallback && (ho.ExeFD >= 0 || ho.ExePath != "") {
			b := ho
			b.Fallback = true
			b.Error = fmt.Sprintf("%s: %v", mc.Version, err)
			eerr := execHandoff(exePathOf(&ho), b, files, sg, nil)
			err = fmt.Errorf("%w; returning to the previous binary failed: %v", err, eerr)
		}
		// The host's files must outlive the exec back: a finalizer would close their descriptors.
		runtime.KeepAlive(hostFiles)
		return err
	}
	if mc.breakResume && !ho.Fallback {
		return fail(errors.New("deliberately broken resume"))
	}
	h, err := newHolder(ctx, Config{Params: ho.Params, Factory: mc.Factory, Version: mc.Version, Logger: mc.Logger,
		Terminate: sg.terminate(), signals: sg})
	if err != nil {
		return fail(err)
	}
	ln, err := listenerFromFile(files[0])
	if err != nil {
		return fail(fmt.Errorf("holder: inherited listener: %w", err))
	}
	h.ln = ln
	h.handoff = &ho
	h.inherited = files
	h.hostFiles = hostFiles
	h.epoch = ho.Epoch
	h.restoring = true
	h.stopPending = ho.StopPending
	h.ring = NewRing(ho.Params.RingBytes, ho.RingEnd)
	h.outAcked = min(ho.OutAcked, ho.RingEnd)
	h.jr.base = ho.EvLast + 1
	h.evAcked = ho.EvAcked

	if ho.StateFD >= 0 {
		state, err := readAt(files[len(files)-1])
		if err != nil {
			h.log.Error("reading the state file failed", "err", err)
		}
		if err := h.restore(state); err != nil {
			return err
		}
	} else {
		go func() {
			select {
			case <-time.After(restoreWait):
			case <-h.ctx.Done():
				return
			}
			h.restoreMu.Lock()
			defer h.restoreMu.Unlock()
			if h.restoring {
				h.log.Warn("no manager brought the state back; restoring without it")
				if err := h.restore(nil); err != nil {
					h.log.Error("restoring failed", "err", err)
					h.cancel()
				}
			}
		}()
	}
	return h.serve()
}

// readAt reads a whole file from offset 0, whatever its descriptor's position.
func readAt(f *os.File) ([]byte, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	b := make([]byte, fi.Size())
	if _, err := f.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return b, nil
}

// restoreFrom fetches the state from the manager on cc and restores the session. It runs before the welcome.
func (h *Holder) restoreFrom(cc *ctlConn) error {
	h.restoreMu.Lock()
	defer h.restoreMu.Unlock()
	if !h.restoring {
		return nil
	}
	if err := cc.send(proto.NeedState{}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cc.ctx, restoreWait)
	defer cancel()
	state, err := receiveState(ctx, func(ctx context.Context) (proto.Frame, error) {
		m, err := cc.c.ReadFrame(ctx)
		if err != nil {
			return nil, err
		}
		return proto.Decode(m)
	})
	if err != nil {
		return err
	}
	return h.restore(state)
}

// restore rebuilds the session from state (nil: none), falling back to the previous binary when the new code
// fails, and to a fresh terminal on the program when that is the last option. The caller holds restoreMu.
func (h *Holder) restore(state []byte) error {
	ho := h.handoff
	rs, _ := h.factory().(Restorer)
	if rs == nil {
		return errors.New("holder: this binary cannot restore sessions")
	}
	var sh *savedHolder
	var hostState []byte
	if state != nil {
		s, host, ring, err := decodeState(state)
		if err != nil {
			h.log.Error("the upgrade state is damaged; restoring without it", "err", err)
		} else {
			sh, hostState = &s, host
			h.mu.Lock()
			h.cfg.Params = s.Params
			h.ring = RestoreRing(s.Params.RingBytes, s.RingEnd, ring)
			h.mu.Unlock()
		}
	}
	host, method, err := h.safeRestore(rs, hostState, sh != nil)
	if err != nil && sh != nil && !ho.Fallback && (ho.ExeFD >= 0 || ho.ExePath != "") {
		h.log.Error("restoring failed; returning to the previous binary", "err", err)
		back := *ho
		back.Fallback = true
		back.Error = fmt.Sprintf("%s: %v", h.cfg.Version, err)
		h.mu.Lock()
		back.StopPending = back.StopPending || h.stopPending
		h.mu.Unlock()
		eerr := execHandoff(exePathOf(ho), back, h.inherited, h.cfg.signals, nil)
		h.log.Error("returning to the previous binary failed", "err", eerr)
	}
	if err != nil && sh != nil {
		h.log.Error("restoring the session failed; starting a fresh terminal on the program", "err", err)
		host, method, err = h.safeRestore(rs, nil, false)
	}
	if err != nil {
		return fmt.Errorf("holder: restoring the session: %w", err)
	}

	h.mu.Lock()
	h.host = host
	h.restoring = false
	if sh != nil {
		h.upgrades = sh.Upgrades
		h.outAcked = min(sh.OutAcked, h.ring.End())
		h.evAcked = sh.EvAcked
		h.jr.base = max(sh.JournalBase, 1)
		h.jr.ents = sh.Journal
		h.exit, h.exitAcked, h.ended = sh.Exit, sh.ExitAcked, sh.Ended
		// The handoff's lock is the newer one (taken at the exec, after lock changes while frozen); handoffs from
		// before it had one leave the state's.
		if !ho.LockKept {
			if l, err := lockFromWire(sh.Lock); err == nil {
				h.lock = l
			} else {
				h.log.Error("the kept lock is damaged", "err", err)
			}
		}
		if sh.PrevCopy != "" && sh.PrevCopy != ho.ExePath {
			os.Remove(sh.PrevCopy)
		}
	}
	h.upgraded = &proto.UpgradeResult{From: ho.From, To: h.cfg.Version, Method: method, Fallback: ho.Fallback,
		Error: ho.Error, Duration: api.Duration(time.Since(ho.Started))}
	if ho.Fallback {
		h.prevCopy = ho.ExePath
	} else if ho.ExePath != "" {
		os.Remove(ho.ExePath)
	}
	stop := h.stopPending
	h.notifyLocked()
	h.mu.Unlock()
	if stop {
		go h.stopForShutdown()
	}
	for _, f := range h.inherited {
		f.Close()
	}
	h.inherited, h.hostFiles = nil, nil
	h.log.Info("session restored after an upgrade", "from", ho.From, "to", h.cfg.Version, "method", method,
		"fallback", ho.Fallback, "took", time.Since(ho.Started))
	h.startWatch()
	return nil
}

// safeRestore calls the factory's Restore and turns a panic into an error.
func (h *Holder) safeRestore(rs Restorer, state []byte, withState bool) (host Host, method string, err error) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Error("restore panicked", "panic", r, "stack", string(debug.Stack()))
			host, method, err = nil, "", fmt.Errorf("restore panicked: %v", r)
		}
	}()
	if !withState {
		state = nil
	}
	ctx, cancel := context.WithTimeout(h.ctx, time.Minute)
	defer cancel()
	p := h.hostParams()
	p.Files = h.hostFiles
	host, method, err = rs.Restore(ctx, p, state, h.handoff.PTY)
	if err == nil && host == nil {
		err = errors.New("restore returned no session")
	}
	if !withState && err == nil {
		method = "empty"
	}
	return host, method, err
}

// encodeState packs the holder's state around the host's.
func (h *Holder) encodeState(host []byte, started time.Time) ([]byte, error) {
	end, ring := h.ringContents()
	h.mu.Lock()
	sh := savedHolder{
		Params: h.cfg.Params, Version: h.cfg.Version, Upgrades: h.upgrades + 1, Started: started,
		Epoch: h.epoch, OutAcked: h.outAcked, EvAcked: h.evAcked, JournalBase: h.jr.base,
		Journal: append([]proto.Event(nil), h.jr.ents...), Exit: h.exit, ExitAcked: h.exitAcked, Ended: h.ended,
		PrevCopy: h.prevCopy, RingEnd: end, RingLen: len(ring), HostLen: len(host), Lock: lockToWire(h.lock),
	}
	h.mu.Unlock()
	hdr, err := api.Encode(sh)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 5+binary.MaxVarintLen64+len(hdr)+len(host)+len(ring))
	out = append(out, stateMagic...)
	out = append(out, stateVersion)
	out = binary.AppendUvarint(out, uint64(len(hdr)))
	out = append(out, hdr...)
	out = append(out, host...)
	return append(out, ring...), nil
}

func (h *Holder) ringContents() (end uint64, data []byte) {
	start, data := h.ring.Contents()
	return start + uint64(len(data)), data
}

// handState sends the state to the manager on cc and waits until the manager confirms it keeps it.
func (cc *ctlConn) handState(ctx context.Context, state []byte) error {
	if int64(len(state)) > proto.MaxStateBytes {
		return fmt.Errorf("the state of %d bytes is over the limit of %d", len(state), int64(proto.MaxStateBytes))
	}
	// A confirmation that arrived after an earlier transfer stopped waiting for it is not this transfer's.
	for drained := false; !drained; {
		select {
		case <-cc.stored:
		default:
			drained = true
		}
	}
	sum := stateSum(state)
	for off := 0; off < len(state); off += proto.ChunkBytes {
		if err := cc.send(proto.StateChunk{Data: state[off:min(len(state), off+proto.ChunkBytes)]}); err != nil {
			return err
		}
	}
	if err := cc.send(proto.StateEnd{Size: int64(len(state)), Sum: sum}); err != nil {
		return err
	}
	t := time.NewTimer(storeTimeout)
	defer t.Stop()
	for {
		select {
		case st := <-cc.stored:
			// One that names other bytes belongs to an earlier transfer; managers that send no sum are matched by
			// size alone.
			if st.Size != int64(len(state)) || st.Sum != "" && st.Sum != sum {
				cc.h.log.Warn("ignoring the confirmation of an earlier state transfer", "size", st.Size, "want", len(state))
				continue
			}
			return nil
		case <-t.C:
			return errors.New("the manager did not confirm the state in time")
		case <-ctx.Done():
			return ctx.Err()
		case <-cc.ctx.Done():
			return errors.New("the manager connection ended")
		}
	}
}

// receiveState reads a state transfer from c: KindState chunks and StateEnd, or NoState (nil state).
func receiveState(ctx context.Context, next func(context.Context) (proto.Frame, error)) ([]byte, error) {
	var buf bytes.Buffer
	for {
		f, err := next(ctx)
		if err != nil {
			return nil, err
		}
		switch f := f.(type) {
		case proto.StateChunk:
			if err := collectState(&buf, f.Data, proto.MaxStateBytes); err != nil {
				return nil, err
			}
		case proto.StateEnd:
			if int64(buf.Len()) != f.Size || stateSum(buf.Bytes()) != f.Sum {
				return nil, fmt.Errorf("%w: transfer of %d bytes does not match %d bytes with sum %s", errDamaged,
					buf.Len(), f.Size, f.Sum)
			}
			return buf.Bytes(), nil
		case proto.NoState:
			return nil, nil
		}
	}
}

// runCanary starts the target binary in check mode with a copy of the state and waits for its verdict.
func runCanary(ctx context.Context, path string, state []byte) error {
	ctx, cancel := context.WithTimeout(ctx, canaryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, HolderArg, modeCheck)
	cmd.Stdin = bytes.NewReader(state)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	cmd.Env = os.Environ()
	err := cmd.Run()
	verdict := strings.TrimSpace(out.String())
	if err == nil && verdict == "ok" {
		return nil
	}
	if verdict == "" {
		verdict = strings.TrimSpace(lastLines(errOut.String(), 5))
	}
	if err == nil {
		err = errors.New("no verdict")
	}
	return fmt.Errorf("the new binary failed its check (%v): %s", err, verdict)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// revokePending applies the revocations recorded while the session was frozen.
func (h *Holder) revokePending() {
	h.mu.Lock()
	list, s := h.revokes, h.host
	h.revokes = nil
	h.mu.Unlock()
	for _, client := range list {
		ctx, cancel := context.WithTimeout(h.ctx, writeTimeout)
		if err := revoke(ctx, s, client); err != nil {
			h.log.Warn("revoking a stream after the upgrade failed", "client", client, "err", err)
		}
		cancel()
	}
}
