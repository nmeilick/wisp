package holder_test

import (
	"errors"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder"
	"github.com/nmeilick/wisp/holder/proto"
)

// Managers are killed again and again while the program writes, sometimes in the middle of a flood that overflows
// the ring. No output may be lost silently, nothing may arrive out of order, every stale manager must be refused,
// and the program must keep running. HOLDER_CHAOS_SEED repeats a run; HOLDER_CHAOS_KILLS sets the number of kills.
func TestChaosManagerKills(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if v, err := strconv.ParseUint(os.Getenv("HOLDER_CHAOS_SEED"), 10, 64); err == nil {
		seed = v
	}
	kills := 30
	if v, err := strconv.Atoi(os.Getenv("HOLDER_CHAOS_KILLS")); err == nil {
		kills = v
	}
	t.Logf("seed %d, %d kills", seed, kills)
	rnd := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	s := spawn(t, holder.Params{Spec: genSpec(t, false, "HOLDER_TEST_INTERVAL_MS=1"), RingBytes: 64 << 10})
	col := &collector{}
	floods, stale := 0, 0
	for i := 0; i < kills; i++ {
		m := mustAdopt(t, s, 0, col)
		flood := rnd.IntN(4) == 0
		if flood {
			// Killed right after asking for more output than the ring holds: the next manager gets a gap.
			m.say("flood " + strconv.Itoa(10000+rnd.IntN(20000)))
			floods++
		} else {
			time.Sleep(time.Duration(rnd.IntN(150)) * time.Millisecond)
		}
		if e := m.conn.Epoch(); e > 1 {
			var rej *holder.RejectError
			if _, err := adopt(t, s, e-1, nil); errors.As(err, &rej) && rej.Reason == proto.RejectStale {
				stale++
			} else {
				t.Errorf("a manager with stale epoch %d was not refused: %v", e-1, err)
			}
		}
		m.conn.Close()
		time.Sleep(time.Duration(rnd.IntN(100)) * time.Millisecond)
	}

	m := mustAdopt(t, s, 0, col)
	eventually(t, 20*time.Second, "the final output", func() bool {
		return col.end() >= info(t, s).Output.End-uint64(64<<10) && col.end() > 0
	})
	m.say("pause")
	time.Sleep(100 * time.Millisecond)
	eventually(t, 20*time.Second, "all output", func() bool { return col.end() == info(t, s).Output.End })
	if st := m.status(); st.Process == nil || st.Process.State != api.StateRunning {
		t.Fatalf("the program did not survive: %+v", st.Process)
	}
	lines := col.check(t)
	var lost uint64
	gaps, _ := col.gapList()
	for _, g := range gaps {
		lost += g[1] - g[0]
	}
	t.Logf("seed %d: %d kills, %d floods, %d stale managers refused, %d bytes, %d lines in order, %d gaps (%d bytes), %d bytes resent",
		seed, kills, floods, stale, col.end(), lines, len(gaps), lost, col.resentBytes())
}
