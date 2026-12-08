package drawn

import (
	"testing"
)

func TestDecoderNamesKeysAndSplitsSequences(t *testing.T) {
	var d decoder
	in := "a\x11\r\x1b[A\x1bOB\x1b[5~\x1b[Z\x1b[15~\x1bOP\x7f é\x1b[<0;5;3M\x1b[I\x1b[12;40R\x1b[200~pa\x1b[ste\x1b[201~"
	var got []event
	// Byte by byte, so every sequence arrives cut.
	for i := range len(in) {
		got = append(got, d.feed([]byte{in[i]})...)
	}
	want := []string{"a", "Ctrl-Q", "Enter", "Up", "Down", "PgUp", "S-Tab", "F5", "F1", "Backspace", "Space", "é"}
	for i, w := range want {
		if got[i].kind != evKey || got[i].key != w {
			t.Fatalf("event %d: %+v, want key %q", i, got[i], w)
		}
	}
	rest := got[len(want):]
	if len(rest) != 4 {
		t.Fatalf("events after the keys: %+v", rest)
	}
	if m := rest[0].mouse; rest[0].kind != evMouse || m.button != 0 || m.x != 4 || m.y != 2 || m.release {
		t.Fatalf("mouse: %+v", rest[0])
	}
	if rest[1].kind != evFocus || !rest[1].focus {
		t.Fatalf("focus: %+v", rest[1])
	}
	if rest[2].kind != evReport || rest[2].row != 12 || rest[2].col != 40 {
		t.Fatalf("report: %+v", rest[2])
	}
	if rest[3].kind != evPaste || rest[3].paste != "pa\x1b[ste" {
		t.Fatalf("paste: %+v", rest[3])
	}
	if d.pending() {
		t.Fatal("bytes left over")
	}
	// A lone Esc waits for the rest, then counts as the key.
	if evs := d.feed([]byte{0x1b}); len(evs) != 0 || !d.pending() {
		t.Fatalf("lone Esc: %+v", evs)
	}
	if evs := d.flush(); len(evs) != 1 || evs[0].key != "Esc" {
		t.Fatalf("flushed Esc: %+v", evs)
	}
}

func TestKeySpecsAndAPIKeyNames(t *testing.T) {
	for spec, want := range map[string]string{"Ctrl-q": "Ctrl-Q", "^Q": "Ctrl-Q", "<C-]>": "Ctrl-]", "C-b": "Ctrl-B",
		"F12": "F12", "x": "x"} {
		if got, ok := parseKeySpec(spec); !ok || got != want {
			t.Errorf("parseKeySpec(%q) = %q, %v; want %q", spec, got, ok, want)
		}
	}
	if _, ok := parseKeySpec("Ctrl-xy"); ok {
		t.Error("Ctrl-xy accepted")
	}
	for name, want := range map[string]string{"Ctrl-C": "C-c", "PgUp": "pageup", "Esc": "escape", "S-Tab": "S-tab",
		"Up": "Up", "q": "q"} {
		if got, err := apiKeyName(name); err != nil || got != want {
			t.Errorf("apiKeyName(%q) = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestDecoderTakesCapabilityRepliesOutOfTheKeys(t *testing.T) {
	var d decoder
	in := "a\x1bP>|kitty(0.35.2)\x1b\\b\x1b[?2026;2$y\x1b]11;rgb:1f1f/1f1f/2828\x07\x1b[?62;22cc"
	var got []event
	for i := range len(in) {
		got = append(got, d.feed([]byte{in[i]})...)
	}
	var keys string
	replies := 0
	for _, ev := range got {
		switch ev.kind {
		case evKey:
			keys += ev.key
		case evReply:
			replies++
		}
	}
	if keys != "abc" || replies != 4 {
		t.Fatalf("keys %q and %d replies from %+v", keys, replies, got)
	}
	// The start of a reply waits longer than a lone Esc for its rest.
	if d.feed([]byte("\x1b]11;rgb:1f")); d.wait() != replyWait {
		t.Fatalf("a cut reply waits %v", d.wait())
	}
	if evs := d.feed([]byte("1f/1f1f/2828\x07")); len(evs) != 1 || evs[0].kind != evReply {
		t.Fatalf("the rest of the reply: %+v", evs)
	}
	// Alt-P is a key once no reply follows.
	evs := append(d.feed([]byte("\x1bP")), d.flush()...)
	if len(evs) != 1 || evs[0].kind != evKey || string(evs[0].raw) != "\x1bP" {
		t.Fatalf("Alt-P: %+v", evs)
	}
}
