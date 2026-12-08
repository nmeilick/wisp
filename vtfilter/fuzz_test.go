package vtfilter

import (
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/term"
)

// replyProbe is a terminal that collects the answers and clipboard writes that output provokes.
type replyProbe struct {
	t       *term.Terminal
	replies []byte
	clip    int
}

func newReplyProbe(tb testing.TB) *replyProbe {
	p := &replyProbe{}
	t, err := term.New(term.Options{Cols: 20, Rows: 5, ScrollbackLines: 10, Clipboard: api.ClipboardAllow,
		Reply: func(b []byte) { p.replies = append(p.replies, b...) },
		Sink: term.SinkFunc(func(e term.Event) {
			if _, ok := e.(term.Clipboard); ok {
				p.clip++
			}
		})})
	if err != nil {
		tb.Fatal(err)
	}
	p.t = t
	return p
}

// fuzzNoAnswers plays filtered output, split at an arbitrary point, into a real terminal: nothing that passes may write
// the clipboard, or with Queries make the terminal answer, or with Strict change what the terminal sends as input.
func fuzzNoAnswers(f *testing.F, o Options) {
	for _, s := range []string{"a\x1b[6nb\x1b[c", "\x1b]52;c;aGk=\x07", "\x1b(\x1b[6n", "\x1bP$q\"p\x1b\\", "\x1b[?996n",
		"\x1b]0;t\x07\x1b]8;;u\x1b\\x\x1b]8;;\x1b\\", "\x1b[>c\x1b[=c\x1b[5n\x1b[18t\x1b[?u", "\xc2\x9b6n", "\x1b#\x1b[6n",
		"\x1b\xffZ", "\x1b\xff[6n", "\x1b\xff]52;c;aGk=\x07", "\x1b[?1;1000;2004;1004h\x1b=\x1b[>1u", "\x1b[20;?2048h", "\x1b[20;?1000h", "\x1b_Gi=1,a=q;\x1b\\", "\x1b]4;1;?\x07", "\x1b[?2048h\x1b[?2026$p"} {
		f.Add([]byte(s), uint8(len(s)/2))
	}
	probe := newReplyProbe(f)
	f.Cleanup(func() { probe.t.Close() })
	f.Fuzz(func(t *testing.T, in []byte, split uint8) {
		// A full reset between inputs, without leaving a reply of its own.
		if err := probe.t.Reset(); err != nil {
			t.Fatal(err)
		}
		probe.replies, probe.clip = nil, 0
		fl := New(o)
		cut := min(int(split), len(in))
		out := append(fl.Feed(in[:cut]), fl.Feed(in[cut:])...)
		if err := probe.t.Write(out); err != nil {
			t.Fatal(err)
		}
		if (len(probe.replies) > 0 && (o.Queries || o.Strict)) || probe.clip > 0 {
			t.Fatalf("%q filtered to %q makes the terminal answer %q (clipboard writes: %d)", in, out, probe.replies,
				probe.clip)
		}
		if m := probe.t.Mode().Modes; o.Strict && m != (api.Modes{}) {
			t.Fatalf("%q filtered to %q leaves input modes %+v", in, out, m)
		}
	})
}

// FuzzClipboard checks the filter of attach streams that filter only the clipboard.
func FuzzClipboard(f *testing.F) { fuzzNoAnswers(f, Options{Clipboard: true}) }

// FuzzStrict checks the filter for playing someone else's recording.
func FuzzStrict(f *testing.F) { fuzzNoAnswers(f, Options{Strict: true}) }

// FuzzQueries checks the filter of attach streams that filter queries and the clipboard.
func FuzzQueries(f *testing.F) { fuzzNoAnswers(f, Options{Queries: true, Clipboard: true}) }
