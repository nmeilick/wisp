package conformance

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/nmeilick/wisp/vt"
)

const continuation = 1 << 20

var oracle = sync.OnceValues(func() (*Oracle, error) {
	wasm, err := os.ReadFile("testdata/ghostty-vt-simd.wasm")
	if err != nil {
		return nil, err
	}
	return NewOracle(context.Background(), wasm)
})

func getOracle(t testing.TB) *Oracle {
	t.Helper()
	o, err := oracle()
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func corpus(t testing.TB) map[string][]byte {
	t.Helper()
	files, err := filepath.Glob("testdata/corpus/*.bin")
	if err != nil || len(files) == 0 {
		t.Fatalf("no corpus: %v", err)
	}
	out := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(f)] = b
	}
	return out
}

// pair is the same input fed to both engines.
type pair struct {
	o *OracleTerminal
	v *vt.Terminal
}

func newPair(t testing.TB, cols, rows uint16) pair {
	t.Helper()
	o, err := getOracle(t).NewTerminal(context.Background(), cols, rows, continuation)
	if err != nil {
		t.Fatal(err)
	}
	v, err := vt.New(vt.Options{Cols: cols, Rows: rows, ContinuationMaxBytes: continuation})
	if err != nil {
		o.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { o.Close(); v.Close() })
	return pair{o, v}
}

// sameScreen reports the first difference between the screens, or "".
func sameScreen(o *OracleTerminal, v *vt.Terminal) string {
	oc, or := o.Size()
	vc, vr := v.Size()
	if oc != vc || or != vr {
		return fmt.Sprintf("size: oracle %dx%d, vt %dx%d", oc, or, vc, vr)
	}
	ox, oy := o.Cursor()
	if c := v.Cursor(); c.X != ox || c.Y != oy {
		return fmt.Sprintf("cursor: oracle %d,%d, vt %d,%d", ox, oy, c.X, c.Y)
	}
	if ot, vtt := o.Title(), v.Title(); ot != vtt {
		return fmt.Sprintf("title: oracle %q, vt %q", ot, vtt)
	}
	og, err := o.Cells()
	if err != nil {
		return "oracle cells: " + err.Error()
	}
	vg, err := VTCells(v)
	if err != nil {
		return "vt cells: " + err.Error()
	}
	for y := range og {
		for x := range og[y] {
			if og[y][x] != vg[y][x] {
				return fmt.Sprintf("cell %d,%d: oracle %+v, vt %+v", x, y, og[y][x], vg[y][x])
			}
		}
	}
	return ""
}

// compare checks that both engines hold the same state after input, that
// their snapshots are byte-identical, and that each restores the other's
// snapshot to the same screen.
func compare(t testing.TB, input []byte, cols, rows uint16) {
	t.Helper()
	p := newPair(t, cols, rows)
	if err := p.o.Write(input); err != nil {
		t.Fatal(err)
	}
	if _, err := p.v.Write(input); err != nil {
		t.Fatal(err)
	}
	if d := sameScreen(p.o, p.v); d != "" {
		t.Fatalf("after write: %s", d)
	}
	osnap, oerr := p.o.Snapshot()
	vsnap, verr := p.v.Snapshot()
	if (oerr == nil) != (verr == nil) {
		t.Fatalf("snapshot errors differ: oracle %v, vt %v", oerr, verr)
	}
	if oerr != nil {
		return
	}
	if !bytes.Equal(osnap, vsnap) {
		t.Fatalf("snapshots differ: oracle %d bytes, vt %d bytes, first difference at %d", len(osnap), len(vsnap), firstDiff(osnap, vsnap))
	}

	vr, err := vt.Restore(bytes.NewReader(osnap), vt.RestoreOptions{})
	if err != nil {
		t.Fatalf("vt restoring the oracle snapshot: %v", err)
	}
	defer vr.Close()
	if d := sameScreen(p.o, vr); d != "" {
		t.Fatalf("vt restored from the oracle snapshot: %s", d)
	}
	or, err := getOracle(t).Restore(context.Background(), vsnap)
	if err != nil {
		t.Fatalf("oracle restoring the vt snapshot: %v", err)
	}
	defer or.Close()
	if d := sameScreen(or, p.v); d != "" {
		t.Fatalf("oracle restored from the vt snapshot: %s", d)
	}
	// The formatter sees scrollback too, which the cell comparison does not.
	for _, vtFormat := range []bool{false, true} {
		want, err := p.o.Format(vtFormat)
		if err != nil {
			t.Fatal(err)
		}
		got, err := or.Format(vtFormat)
		if err != nil {
			t.Fatal(err)
		}
		if want != got {
			t.Fatalf("formatter output (vt=%v) differs after restoring the vt snapshot: first difference at %d", vtFormat, firstDiff([]byte(want), []byte(got)))
		}
	}
}

func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func TestCorpus(t *testing.T) {
	for name, input := range corpus(t) {
		t.Run(name, func(t *testing.T) { compare(t, input, 80, 24) })
	}
}

// TestChunkedWrites feeds the translated engine in odd-sized pieces, which
// split sequences and UTF-8 characters, and the oracle in one piece.
func TestChunkedWrites(t *testing.T) {
	for name, input := range corpus(t) {
		t.Run(name, func(t *testing.T) {
			p := newPair(t, 80, 24)
			p.o.Write(input)
			for i := 0; i < len(input); i += 7 {
				p.v.Write(input[i:min(i+7, len(input))])
			}
			if d := sameScreen(p.o, p.v); d != "" {
				t.Fatal(d)
			}
		})
	}
}

func FuzzEngines(f *testing.F) {
	for _, input := range corpus(f) {
		f.Add(input[:min(len(input), 4096)])
	}
	f.Add([]byte("\x1b[3"))                           // unfinished CSI
	f.Add([]byte("\xe6\x97"))                         // unfinished UTF-8
	f.Add([]byte("\x1b]8;;http://a\x1b\\link\x1b]8")) // unfinished OSC
	f.Add([]byte("\x1bP1$r\x1b\\\x1b_Gq=1\x1b\\"))    // DCS and APC
	f.Fuzz(func(t *testing.T, input []byte) {
		compare(t, input, 40, 10)
	})
}

// randomStream returns input dense in escape sequences, built from pieces
// the parser treats differently: text, UTF-8, controls, and CSI, OSC, DCS,
// and ESC sequences with random parameters, sometimes cut short.
func randomStream(r *rand.Rand) []byte {
	var b []byte
	finals := "@ABCDEFGHIJKLMPSTXZ`abcdefghlmnpqrstu"
	for range 50 + r.IntN(400) {
		switch r.IntN(9) {
		case 0, 1:
			for range 1 + r.IntN(30) {
				b = append(b, byte(' '+r.IntN(95)))
			}
		case 2:
			b = utf8.AppendRune(b, rune(0xa0+r.IntN(0x2ff60)))
		case 3:
			b = append(b, "\r\n\t\b\x07\x0e\x0f\x1b"[r.IntN(8)])
		case 4, 5:
			b = append(b, "\x1b["...)
			if r.IntN(4) == 0 {
				b = append(b, "?>=!"[r.IntN(4)])
			}
			for i := range r.IntN(4) {
				if i > 0 {
					b = append(b, ";:"[r.IntN(2)])
				}
				b = strconv.AppendInt(b, int64(r.IntN(r.IntN(3000)+1)), 10)
			}
			if r.IntN(10) == 0 {
				b = append(b, " $#'*"[r.IntN(5)])
			}
			b = append(b, finals[r.IntN(len(finals))])
		case 6:
			b = fmt.Appendf(b, "\x1b]%d;%s", []int{0, 2, 4, 7, 8, 10, 11, 52, 133, 1337, 7501}[r.IntN(11)], "x;y=z")
			b = append(b, []string{"\x07", "\x1b\\", ""}[r.IntN(3)]...)
		case 7:
			b = append(b, "\x1b"...)
			b = append(b, "78DEHMcZ=>()#%"[r.IntN(14)])
			b = append(b, byte('0'+r.IntN(10)))
		case 8:
			b = append(b, []string{"\x1bP$q m\x1b\\", "\x1bP+q544e\x1b\\", "\x1b_Ga=q,i=1;AAAA\x1b\\", "\x1b[?1049h", "\x1b[?1049l", "\x1b[2;5r", "\x1b#8"}[r.IntN(7)]...)
		}
	}
	return b
}

// TestRandomStreams compares 60 generated streams; set
// VT_CONFORMANCE_STREAMS to run more.
func TestRandomStreams(t *testing.T) {
	n := 60
	if testing.Short() {
		n = 10
	}
	if v, err := strconv.Atoi(os.Getenv("VT_CONFORMANCE_STREAMS")); err == nil {
		n = v
	}
	r := rand.New(rand.NewPCG(7, 11))
	for i := range n {
		input := randomStream(r)
		t.Run(strconv.Itoa(i), func(t *testing.T) { compare(t, input, 40, 10) })
	}
}
