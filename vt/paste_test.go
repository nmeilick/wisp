package vt

import (
	"errors"
	"testing"
)

func TestPasteFollowsBracketedMode(t *testing.T) {
	rec := &recorder{}
	term := newTerm(t, Options{Effects: rec})
	if _, err := term.Paste([]byte("a\nb"), PasteOptions{}); !errors.Is(err, ErrRejected) {
		t.Fatalf("unsafe unbracketed paste: %v", err)
	}
	if ok, err := term.Paste([]byte("a\nb"), PasteOptions{AllowUnsafe: true}); !ok || err != nil || rec.pty.String() != "a\rb" {
		t.Fatalf("allowed paste %v %v %q", ok, err, rec.pty.String())
	}
	rec.pty.Reset()
	term.WriteString("\x1b[?2004h")
	if ok, err := term.Paste([]byte("hi\nthere"), PasteOptions{}); !ok || err != nil {
		t.Fatalf("bracketed paste %v %v", ok, err)
	}
	if got := rec.pty.String(); got != "\x1b[200~hi\nthere\x1b[201~" {
		t.Fatalf("bracketed output %q", got)
	}
}

func TestPasteSafetyAndEncoding(t *testing.T) {
	term := newTerm(t, Options{})
	if !term.IsPasteSafe([]byte("ls -l")) || term.IsPasteSafe([]byte("rm -rf /\n")) || term.IsPasteSafe([]byte("x\x1b[201~y")) {
		t.Fatal("IsPasteSafe misjudged")
	}
	b, err := term.EncodePaste([]byte("a\x1bb"), true)
	if err != nil || string(b) != "\x1b[200~a b\x1b[201~" {
		t.Fatalf("EncodePaste %q %v", b, err)
	}
}
