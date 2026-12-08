package vt

import (
	"errors"
	"testing"
)

func newKeyEncoder(t *testing.T, term *Terminal) *KeyEncoder {
	t.Helper()
	e, err := term.NewKeyEncoder()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func encodeKey(t *testing.T, e *KeyEncoder, ev KeyEvent) string {
	t.Helper()
	b, err := e.Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestKeyArrowFollowsCursorKeyMode(t *testing.T) {
	term := newTerm(t, Options{})
	e := newKeyEncoder(t, term)
	up := KeyEvent{Action: KeyActionPress, Key: KeyArrowUp}
	if got := encodeKey(t, e, up); got != "\x1b[A" {
		t.Fatalf("normal mode %q", got)
	}
	term.WriteString("\x1b[?1h")
	if err := e.SyncFromTerminal(); err != nil {
		t.Fatal(err)
	}
	if got := encodeKey(t, e, up); got != "\x1bOA" {
		t.Fatalf("application mode %q", got)
	}
}

func TestKeyCtrlCAndKittyFlags(t *testing.T) {
	term := newTerm(t, Options{})
	e := newKeyEncoder(t, term)
	ctrlC := KeyEvent{Action: KeyActionPress, Key: KeyC, Mods: ModCtrl, Text: "c", UnshiftedCodepoint: 'c'}
	if got := encodeKey(t, e, ctrlC); got != "\x03" {
		t.Fatalf("legacy ctrl+c %q", got)
	}
	if err := e.SetOptions(KeyEncoderOptions{KittyFlags: KittyKeyDisambiguate}); err != nil {
		t.Fatal(err)
	}
	if got := encodeKey(t, e, ctrlC); got != "\x1b[99;5u" {
		t.Fatalf("kitty ctrl+c %q", got)
	}
}

func TestKeyAltPrefix(t *testing.T) {
	term := newTerm(t, Options{})
	e := newKeyEncoder(t, term)
	if err := e.SetOptions(KeyEncoderOptions{AltESCPrefix: true}); err != nil {
		t.Fatal(err)
	}
	ev := KeyEvent{Action: KeyActionPress, Key: KeyA, Mods: ModAlt, Text: "a", UnshiftedCodepoint: 'a'}
	if got := encodeKey(t, e, ev); got != "\x1ba" {
		t.Fatalf("alt+a %q", got)
	}
}

func TestKeyEncoderClosed(t *testing.T) {
	term := newTerm(t, Options{})
	e := newKeyEncoder(t, term)
	e.Close()
	if _, err := e.Encode(KeyEvent{Action: KeyActionPress, Key: KeyA}); !errors.Is(err, ErrClosed) {
		t.Fatalf("encode after close: %v", err)
	}
}
