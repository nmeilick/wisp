//go:build linux || darwin

package holder_test

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/stream"
)

// readOutput reads attach frames until the output so far contains want, and returns that output and the offset
// after it.
func readOutput(t *testing.T, att wisp.Attachment, want string) (string, uint64, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var sb strings.Builder
	var off uint64
	resumed := false
	for first := true; !strings.Contains(sb.String(), want); first = false {
		f, err := att.Recv(ctx)
		if err != nil {
			t.Fatalf("reading for %q: %v (got %q)", want, err, sb.String())
		}
		switch f := f.(type) {
		case api.Output:
			resumed = resumed || first
			sb.Write(f.Data)
			if f.Offset > 0 {
				off = f.Offset
			}
		case api.Reset:
			off = f.Offset
		case api.Redraw:
			sb.Write(f.Data)
		}
	}
	return sb.String(), off, resumed
}

// A real session carries its program, screen, and attach offsets across an upgrade: a client resumes from the
// offset it had before the exec and gets exactly the output that followed.
func TestUpgradeRealSessionKeepsProgramScreenAndResume(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	att, err := m.conn.Session().Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	m.say("hello")
	_, off, _ := readOutput(t, att, "you said hello\r\n$ ")
	att.Close(ctx)
	pid := m.status().Process.PID
	screen := m.screen()

	res, err := upgrade(t, m, copyExe(t, "v2"))
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if res.To != "v2" || res.Method != "snapshot" || res.Fallback {
		t.Fatalf("result %+v", res)
	}
	if got := m.status().Process.PID; got != pid {
		t.Fatalf("program pid %d after the upgrade, want %d", got, pid)
	}
	if got := m.screen(); got != screen {
		t.Fatalf("screen changed:\nbefore:\n%s\nafter:\n%s", screen, got)
	}
	m.say("again")
	eventually(t, 10*time.Second, "the answer after the upgrade", func() bool { return strings.Contains(m.screen(), "you said again") })
	att, err = m.conn.Session().Attach(ctx, api.AttachOptions{From: &off})
	if err != nil {
		t.Fatalf("attach from %d: %v", off, err)
	}
	defer att.Close(ctx)
	out, _, resumed := readOutput(t, att, "you said again")
	if !resumed || !strings.HasPrefix(out, "again") {
		t.Fatalf("resumed attach (resumed %v) began with %q, want the echo of the next input", resumed, out)
	}
}

// TestUpgradeKeepsTheWritersColors checks that the colors a writer's terminal brought still answer the program's
// color queries after the holder upgraded.
func TestUpgradeKeepsTheWritersColors(t *testing.T) {
	// Each line typed makes the program ask for the background and say whether the answer is the writer's.
	script := `while :; do
  stty icanon echo; read -r l
  stty -icanon -echo min 0 time 10
  printf '\033]11;?\033\\'
  case $(dd bs=64 count=1 2>/dev/null) in *f0f0/f0f0/e0e0*) printf 'LI%sOK\n' G;; *) echo other;; esac
done`
	s := spawn(t, holder.Params{Spec: api.Spec{Program: api.Program{Argv: []string{"sh", "-c", script}}, Cols: 80, Rows: 24}})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	att, err := m.conn.Session().Attach(ctx, api.AttachOptions{Role: api.RoleWriter,
		Colors: &api.Colors{Fg: api.RGB(0x10, 0x20, 0x30), Bg: api.RGB(0xf0, 0xf0, 0xe0)}})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	att.Close(ctx)
	m.say("before")
	eventually(t, 10*time.Second, "the writer's colors before the upgrade", func() bool {
		return strings.Count(m.screen(), "LIGOK") == 1
	})
	if _, err := upgrade(t, m, copyExe(t, "v2")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	m.say("after")
	eventually(t, 10*time.Second, "the writer's colors after the upgrade", func() bool {
		return strings.Count(m.screen(), "LIGOK") == 2
	})
}

// A filtered attach stream resumes exactly across an upgrade after plain output that wrapped the ring: the new image
// takes over where the old image's filter stood, which the ring alone, starting inside unknown output, cannot tell.
func TestUpgradeKeepsFilterPlaceForResume(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t), RingBytes: 16 << 10})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	att, err := m.conn.Session().Attach(ctx, api.AttachOptions{FilterQueries: true})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	text := strings.Repeat("p", 1000)
	for i := range 40 {
		m.say(text + strconv.Itoa(i))
	}
	_, off, _ := readOutput(t, att, "you said "+text+"39\r\n$ ")
	att.Close(ctx)

	if _, err := upgrade(t, m, copyExe(t, "v2")); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	m.say("again")
	eventually(t, 10*time.Second, "the answer after the upgrade", func() bool { return strings.Contains(m.screen(), "you said again") })
	att, err = m.conn.Session().Attach(ctx, api.AttachOptions{From: &off, FilterQueries: true})
	if err != nil {
		t.Fatalf("attach from %d: %v", off, err)
	}
	defer att.Close(ctx)
	out, _, resumed := readOutput(t, att, "you said again")
	if !resumed || !strings.HasPrefix(out, "again") {
		t.Fatalf("resumed attach (resumed %v) began with %.80q, want the echo of the next input", resumed, out)
	}
}

// A new binary that fails right after the exec, before it restores anything, returns to the previous binary, which
// keeps the file recording going.
func TestUpgradeReturnsWhenResumeFails(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "session.cast")
	if _, err := m.conn.Session().StartRecording(ctx, api.RecordingSpec{Path: path}); err != nil {
		t.Fatalf("start recording: %v", err)
	}
	m.say("before")
	eventually(t, 10*time.Second, "the answer", func() bool { return strings.Contains(m.screen(), "you said before") })
	res, err := upgrade(t, m, copyExe(t, "breakresume"))
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !res.Fallback || res.To != "v1" || !strings.Contains(res.Error, "deliberately broken resume") {
		t.Fatalf("result %+v, want a return to v1", res)
	}
	m.say("after")
	eventually(t, 10*time.Second, "the answer after the return", func() bool { return strings.Contains(m.screen(), "you said after") })
	if r, err := m.conn.Session().Recording(ctx); err != nil || !r.Active {
		t.Fatalf("recording after the return: %+v, %v", r, err)
	}
	eventually(t, 10*time.Second, "the recording to keep writing", func() bool {
		b, _ := os.ReadFile(path)
		return strings.Count(string(b), "you said after") == 1
	})
}

// When the manager that held the state (NoDiskState) dies during the upgrade, the new image restores without it:
// the program keeps running, output offsets keep growing, and the lost ring contents arrive as a gap.
func TestRestoreWithoutStateAfterManagerLoss(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=2"), NoDiskState: true})
	col := &collector{}
	m0 := mustAdopt(t, s, 0, col)
	eventually(t, 10*time.Second, "output", func() bool { return col.end() > 2000 })
	pid := m0.status().Process.PID

	// A manager that takes the state and dies before it brings it back.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nc, err := s.rv.Dial(ctx, s.id)
	if err != nil {
		t.Fatal(err)
	}
	c := stream.NewPipe(nc, stream.PipeOptions{MaxFrameBytes: proto.MaxFrameBytes})
	recv := func() proto.Frame {
		m, err := c.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("raw manager: %v", err)
		}
		f, err := proto.Decode(m)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	send := func(f proto.Frame) {
		m, _ := proto.Encode(f)
		if err := c.WriteFrame(ctx, m); err != nil {
			t.Fatalf("raw manager: %v", err)
		}
	}
	inf := recv().(proto.Info)
	send(proto.Hello{Proto: proto.Version, Epoch: inf.Epoch + 1, Features: []string{proto.FeatureStateStore}})
	if _, ok := recv().(proto.Welcome); !ok {
		t.Fatal("raw manager was not welcomed")
	}
	args, _ := api.Encode(proto.UpgradeArgs{Path: copyExe(t, "v2")})
	send(proto.Call{ID: 1, Method: proto.MethodUpgrade, Args: args})
	for {
		f := recv()
		if r, ok := f.(proto.Reply); ok {
			t.Fatalf("upgrade refused: %v", r.Error)
		}
		if e, ok := f.(proto.StateEnd); ok {
			send(proto.StateStored{Size: e.Size})
			break
		}
	}
	// Dead from here on: the exec closes the connection, and this manager never brings the state back.
	for {
		if _, err := c.ReadFrame(ctx); err != nil {
			break
		}
	}
	c.Close()

	var m *manager
	eventually(t, 20*time.Second, "a manager to adopt the restoring holder", func() bool {
		var err error
		m, err = adopt(t, s, 0, col)
		return err == nil
	})
	if u := m.conn.Welcome().Upgrade; u == nil || u.Method != "empty" || u.To != "v2" {
		t.Fatalf("upgrade result %+v, want a restore without state", u)
	}
	if got := m.status().Process.PID; got != pid {
		t.Fatalf("program pid %d, want %d", got, pid)
	}
	end := info(t, s).Output.End
	eventually(t, 10*time.Second, "output after the restore", func() bool { return col.end() > end+2000 })
	if g, _ := col.gapList(); len(g) == 0 {
		t.Fatal("the lost ring contents were not reported as a gap")
	}
	col.check(t)
}

// A SIGTERM that reaches the new image after the exec, before the holder handles signals, is held and acted on
// once the session is restored: the program ends by shutdown and the holder lives on.
func TestUpgradeHoldsSIGTERMAcrossExec(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	type result struct {
		res proto.UpgradeResult
		err error
	}
	done := make(chan result, 1)
	path := copyExe(t, "slowresume")
	go func() {
		res, err := upgrade(t, m, path)
		done <- result{res, err}
	}()
	// The new image runs once the holder's arguments say resume; it waits a second before it starts.
	eventually(t, 30*time.Second, "the exec", func() bool {
		out, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(s.pid)).Output()
		return err == nil && strings.Contains(string(out), " resume ")
	})
	time.Sleep(200 * time.Millisecond)
	if err := syscall.Kill(s.pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatalf("upgrade: %v", r.err)
	}
	if r.res.To != "slowresume" {
		t.Fatalf("result %+v", r.res)
	}
	eventually(t, 10*time.Second, "the program to end by shutdown", func() bool {
		p := m.status().Process
		return p.State == api.StateEnded && p.Exit != nil && p.Exit.EndedBy == api.EndedByShutdown
	})
	if i := info(t, s); i.PID != s.pid {
		t.Fatalf("holder pid %d, want %d", i.PID, s.pid)
	}
}

// A file recording runs on across an upgrade: the new image writes into the same file, which reads as one valid
// cast with every output once and times that never go back.
func TestUpgradeKeepsFileRecording(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t)})
	m := mustAdopt(t, s, 0, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "session.cast")
	if _, err := m.conn.Session().StartRecording(ctx, api.RecordingSpec{Path: path}); err != nil {
		t.Fatalf("start recording: %v", err)
	}
	m.say("hello")
	eventually(t, 10*time.Second, "the answer", func() bool { return strings.Contains(m.screen(), "you said hello") })

	res, err := upgrade(t, m, copyExe(t, "v2"))
	if err != nil || res.Fallback {
		t.Fatalf("upgrade: %+v, %v", res, err)
	}
	if r, err := m.conn.Session().Recording(ctx); err != nil || !r.Active || r.Path != path {
		t.Fatalf("recording after the upgrade: %+v, %v", r, err)
	}
	m.say("again")
	eventually(t, 10*time.Second, "the answer after the upgrade", func() bool { return strings.Contains(m.screen(), "you said again") })
	if _, err := m.conn.Session().StopRecording(ctx); err != nil {
		t.Fatalf("stop recording: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cr, err := record.NewCastReader(f)
	if err != nil {
		t.Fatalf("cast header: %v", err)
	}
	var out strings.Builder
	var last time.Duration
	for {
		ev, err := cr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("reading the cast: %v", err)
		}
		if ev.Time < last {
			t.Fatalf("event at %v after one at %v", ev.Time, last)
		}
		last = ev.Time
		if ev.Code == record.CodeOutput {
			out.WriteString(ev.Data)
		}
	}
	for _, want := range []string{"you said hello", "you said again"} {
		if n := strings.Count(out.String(), want); n != 1 {
			t.Fatalf("%q appears %d times in the recording:\n%q", want, n, out.String())
		}
	}
}

// A SIGTERM that arrives while the session is frozen for an upgrade is not lost: the new image stops the program
// once it restored the session.
func TestUpgradeCarriesSIGTERMWhileFrozen(t *testing.T) {
	s := spawn(t, holder.Params{Spec: shellSpec(t), NoDiskState: true})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nc, err := s.rv.Dial(ctx, s.id)
	if err != nil {
		t.Fatal(err)
	}
	c := stream.NewPipe(nc, stream.PipeOptions{MaxFrameBytes: proto.MaxFrameBytes})
	defer c.Close()
	recv := func() proto.Frame {
		m, err := c.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("raw manager: %v", err)
		}
		f, err := proto.Decode(m)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	send := func(f proto.Frame) {
		m, _ := proto.Encode(f)
		if err := c.WriteFrame(ctx, m); err != nil {
			t.Fatalf("raw manager: %v", err)
		}
	}
	inf := recv().(proto.Info)
	send(proto.Hello{Proto: proto.Version, Epoch: inf.Epoch + 1, Features: []string{proto.FeatureStateStore}})
	if _, ok := recv().(proto.Welcome); !ok {
		t.Fatal("raw manager was not welcomed")
	}
	args, _ := api.Encode(proto.UpgradeArgs{Path: copyExe(t, "v2")})
	send(proto.Call{ID: 1, Method: proto.MethodUpgrade, Args: args})
	for {
		f := recv()
		if r, ok := f.(proto.Reply); ok {
			t.Fatalf("upgrade refused: %v", r.Error)
		}
		if e, ok := f.(proto.StateEnd); ok {
			// Frozen, waiting for the manager to store the state.
			if err := syscall.Kill(s.pid, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			time.Sleep(100 * time.Millisecond) // the signal's delivery is asynchronous; nothing to poll for
			send(proto.StateStored{Size: e.Size})
			break
		}
	}
	for {
		if _, err := c.ReadFrame(ctx); err != nil {
			break
		}
	}

	var m *manager
	eventually(t, 20*time.Second, "a manager to adopt the restored holder", func() bool {
		var err error
		m, err = adopt(t, s, 0, nil)
		return err == nil
	})
	eventually(t, 10*time.Second, "the program to end by shutdown", func() bool {
		p := m.status().Process
		return p.State == api.StateEnded && p.Exit != nil && p.Exit.EndedBy == api.EndedByShutdown
	})
	if i := info(t, s); i.PID != s.pid {
		t.Fatalf("holder pid %d, want %d", i.PID, s.pid)
	}
}
