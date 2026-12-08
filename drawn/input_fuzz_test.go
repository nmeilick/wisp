package drawn

import (
	"testing"
	"unicode/utf8"
)

// FuzzInputDecoder splits a person's terminal input into events, fed in two parts and then flushed: the events
// never claim more bytes than came in, and a key's name is valid UTF-8.
func FuzzInputDecoder(f *testing.F) {
	for _, s := range []string{"a\x1b[A\x1b[1;5C\x1bOP\x1b[15~", "\x1b[<0;10;5M\x1b[<64;1;1m\x1b[I\x1b[O\x1b[12;40R",
		"\x1b[200~pasted\x1b[201~", "\x1b[97;5u\x1b[13;1:3u\x1b[1;2:1A\x1b[57399u\x1b[1114112u", "\x1bx\x1b\x1b\xc3\xa9\x1b"} {
		f.Add([]byte(s), uint8(len(s)/2))
	}
	f.Fuzz(func(t *testing.T, in []byte, split uint8) {
		var d decoder
		cut := min(int(split), len(in))
		evs := d.feed(in[:cut])
		evs = append(evs, d.feed(in[cut:])...)
		evs = append(evs, d.flush()...)
		raw := 0
		for _, ev := range evs {
			raw += len(ev.raw)
			if !utf8.ValidString(ev.key) {
				t.Fatalf("key name %q is not valid UTF-8", ev.key)
			}
			if ev.kind == evMouse && (ev.mouse.x < 0 || ev.mouse.y < 0) {
				t.Fatalf("mouse report at %d,%d", ev.mouse.x, ev.mouse.y)
			}
			if len(ev.paste) > maxPaste {
				t.Fatalf("paste of %d bytes", len(ev.paste))
			}
		}
		if raw > len(in) {
			t.Fatalf("events claim %d bytes of %d", raw, len(in))
		}
		if d.pending() {
			t.Fatalf("bytes wait after a flush: %q", d.buf)
		}
	})
}

func FuzzParseKeySpec(f *testing.F) {
	for _, s := range []string{"Ctrl-q", "^Q", "C-q", "<C-q>", "F12", "x", "^?", "é"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		name, ok := parseKeySpec(s)
		if ok && name == "" {
			t.Fatalf("%q is a valid key without a name", s)
		}
	})
}
