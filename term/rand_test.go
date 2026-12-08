package term

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
)

// TestRandomOpsKeepTrackingConsistent drives random scrolls, region scrolls, insertions, deletions, erases, screen
// switches, and resets, and checks after every write that the tracked rows match the engine's screen and that every
// visible change took a seq.
func TestRandomOpsKeepTrackingConsistent(t *testing.T) {
	ops := []string{"\r\n", "\x1bM", "\x1b[M", "\x1b[L", "\x1b[S", "\x1b[T", "\x1b[2J", "\x1b[K", "\x1b[J", "\x1b[1J",
		"\x1b[2;5r", "\x1b[r", "\x1b[3;4r", "\x1b[H", "\x1b[5;1H", "\x1b[2;1H", "\x1b[3;1H", "x", "ab", "\x1b[?1049h",
		"\x1b[?1049l", "\x1b[2X", "\x1b[P", "\x1b[@", "\x1b[31m", "\x1b[0m", "\x1b[41m", "\x1bc", "\x1b[3J", "\x1b[?6h",
		"\x1b[?6l", "\x1b[2M", "\x1b[3L", "\x1b[2S", "\x1b[2T", "\x1b#8"}
	seeds := 500
	if testing.Short() {
		seeds = 100
	}
	f := newFixture(t, 10, 6)
	for seed := range seeds {
		rnd := rand.New(rand.NewSource(int64(seed)))
		// One terminal for all seeds (engines are costly to create): start each from a reset with no history.
		f.write("\x1b[?1049l\x1bc\x1b[3J")
		f.write("t0\r\nt1\r\nt2\r\nt3\r\nt4\r\nt5")
		var hist []string
		for step := range 12 {
			var b strings.Builder
			for range 1 + rnd.Intn(3) {
				b.WriteString(ops[rnd.Intn(len(ops))])
			}
			seq := f.Seq()
			before := f.text(api.ViewSpec{Format: api.FormatVT})
			f.write(b.String())
			hist = append(hist, b.String())
			var rows []string
			for _, r := range f.tr.rows {
				rows = append(rows, strings.TrimRight(r.text, " "))
			}
			if got, want := strings.TrimRight(strings.Join(rows, "\n"), "\n"), f.text(api.ViewSpec{}); got != want {
				t.Fatalf("seed %d step %d: tracked rows %q, screen %q\nops %q", seed, step, got, want, hist)
			}
			if f.text(api.ViewSpec{Format: api.FormatVT}) != before && f.Seq() == seq {
				t.Fatalf("seed %d step %d: the screen changed without a seq\nops %q", seed, step, hist)
			}
		}
	}
}
