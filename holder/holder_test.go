package holder_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
)

// A fresh manager adopts a holder with a higher epoch; the replaced manager is fenced, a stale epoch is refused, and
// calls and attach streams reach the real session.
func TestAdoptionFencesTheReplacedManager(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=100")})
	a := mustAdopt(t, s, 1, nil)
	a.say("say hello")
	eventually(t, 10*time.Second, "the echo on the screen", func() bool { return strings.Contains(a.screen(), "S hello") })

	b := mustAdopt(t, s, 0, nil)
	if b.conn.Epoch() != 2 {
		t.Fatalf("second manager epoch %d, want 2", b.conn.Epoch())
	}
	eventually(t, 15*time.Second, "the first manager to be fenced", func() bool {
		return errors.Is(a.closedErr(), holder.ErrFenced)
	})
	var rej *holder.RejectError
	if _, err := adopt(t, s, 1, nil); !errors.As(err, &rej) || rej.Reason != proto.RejectStale {
		t.Fatalf("stale epoch: %v, want a stale rejection", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	att, err := b.conn.Session().Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if att.Ready().Session == nil || att.Ready().Session.ID != s.id {
		t.Fatalf("ready frame: %+v", att.Ready())
	}
	f, err := att.Recv(ctx)
	if err != nil {
		t.Fatalf("first attach frame: %v", err)
	}
	if _, ok := f.(api.Reset); !ok {
		t.Fatalf("first attach frame is %T, want a reset", f)
	}
	att.Close(ctx)

	if err := b.conn.Session().Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	eventually(t, 10*time.Second, "the holder to end after removal", func() bool { return gone(s) })
}

// Output keeps flowing into the ring while no manager is connected; the next manager resumes at the acknowledged
// offset without loss, and output that overflowed the ring arrives as an explicit gap.
func TestOutputResumesAfterManagerLossWithGaps(t *testing.T) {
	const ring = 64 << 10
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=5"), RingBytes: ring})
	col := &collector{}
	a := mustAdopt(t, s, 0, col)
	eventually(t, 10*time.Second, "output", func() bool { return col.end() > 2000 })
	a.conn.Close()

	before := info(t, s).Output.End
	eventually(t, 10*time.Second, "output without a manager", func() bool { return info(t, s).Output.End > before+2000 })
	b := mustAdopt(t, s, 0, col)
	eventually(t, 10*time.Second, "the backlog", func() bool { return col.end() > before+2000 })
	if g, _ := col.gapList(); len(g) != 0 {
		t.Fatalf("gaps without overflow: %v", g)
	}

	b.say("pause")
	b.say("flood 20000") // about 200 KiB, more than the ring
	b.conn.Close()
	eventually(t, 10*time.Second, "the flood", func() bool { i := info(t, s); return i.Output.End-i.Output.Acked > ring })
	// Acknowledgements the closed manager sent can still reach the holder after this; the welcome tells where the
	// next manager resumes.
	acked := info(t, s).Output.Acked
	_, froms := col.gapList()
	reported := len(froms)
	c := mustAdopt(t, s, 0, col)
	if w := c.conn.Welcome().Output; w < acked {
		t.Fatalf("resuming at %d, before the acknowledged offset %d", w, acked)
	} else {
		acked = w
	}
	c.say("resume")
	eventually(t, 10*time.Second, "output after the gap", func() bool {
		i := info(t, s)
		g, _ := col.gapList()
		return len(g) > 0 && col.end() >= i.Output.End-100
	})
	// The closed manager may have delivered output past the acknowledged offset, which trims the collected gap; the
	// holder itself must report the gap from where the next manager resumes.
	gaps, froms := col.gapList()
	from := froms[reported:]
	if g := gaps[0]; len(from) == 0 || from[0] != acked || g[1] <= g[0] {
		t.Fatalf("gap %v reported from %v, want one starting at the acknowledged offset %d", g, from, acked)
	}
	if n := col.check(t); n >= 0 && n < 1000 {
		t.Fatalf("only %d lines checked", n)
	}
}

// The exit is handed over after all output and repeated on every new connection until a manager acknowledges it;
// an ended holder without a manager exits after the orphan limit.
func TestExitHandoffAndOrphanLimit(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=10000"),
		Orphan: api.Duration(1500 * time.Millisecond)})
	a := mustAdopt(t, s, 0, nil)
	a.say("exit 3")
	a.conn.Close() // gone before the exit is acknowledged
	eventually(t, 10*time.Second, "the program to end", func() bool { return info(t, s).Ended })

	block := make(chan struct{})
	b := mustAdopt(t, s, 0, &collector{}, func(o *holder.AdoptOptions) {
		next := o.Handlers.Exit
		o.Handlers.Exit = func(e proto.Exit) {
			next(e)
			<-block // killed inside the handler: never acknowledged
		}
	})
	eventually(t, 10*time.Second, "the exit", func() bool { return len(b.exitList()) == 1 })
	b.conn.Close()
	close(block)

	c := mustAdopt(t, s, 0, nil)
	eventually(t, 10*time.Second, "the exit again", func() bool { return len(c.exitList()) == 1 })
	if e := c.exitList()[0]; e.Exit.Code == nil || *e.Exit.Code != 3 {
		t.Fatalf("exit %+v, want code 3", e.Exit)
	}
	eventually(t, 5*time.Second, "the acknowledgement", func() bool { return !info(t, s).Ended })
	c.conn.Detach(context.Background())
	eventually(t, 10*time.Second, "the orphaned holder to exit", func() bool { return gone(s) })
}

// A holder outlives the manager process that spawned it (in a job that kills its processes on Windows) and is
// adopted by another.
func TestHolderSurvivesManagerProcess(t *testing.T) {
	s, kill := spawnFromProcess(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=10")})
	kill()
	col := &collector{}
	m := mustAdopt(t, s, 0, col)
	eventually(t, 10*time.Second, "output from the surviving holder", func() bool { return col.end() > 500 })
	if st := m.status(); st.Process == nil || st.Process.State != api.StateRunning {
		t.Fatalf("status after the manager died: %+v", st.Process)
	}
}

// Rendezvous endpoints cannot be squatted: a second listener for the same ID fails.
func TestRendezvousRefusesSecondListener(t *testing.T) {
	rv := holder.Rendezvous{Dir: runtimeDir(t)}
	id := newID(t)
	ln, err := rv.Listen(id)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	defer rv.Unpublish(id)
	if l2, err := rv.Listen(id); err == nil {
		l2.Close()
		t.Fatal("a second listener for the same id succeeded")
	}
	ids, err := rv.List()
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("list: %v %v", ids, err)
	}
}

// A holder whose rendezvous directory was deleted stops its running program and exits once no manager came for the
// orphan limit, so a test's deleted realm leaves no processes behind.
func TestHolderExitsWhenItsRealmIsGone(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=10000"),
		Orphan: api.Duration(time.Second)})
	if err := os.RemoveAll(s.rv.Dir); err != nil {
		t.Fatal(err)
	}
	eventually(t, 15*time.Second, "the holder of the deleted realm to exit", func() bool { return gone(s) })
}

// A holder reports the binary it runs from, so a manager knows which pinned binaries are still in use.
func TestHolderReportsItsBinary(t *testing.T) {
	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=10000")})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if got := info(t, s).Exe; got != exe {
		t.Fatalf("the holder reports %q, want %q", got, exe)
	}
}
