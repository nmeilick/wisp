package vt

import (
	"strings"
	"testing"
)

func benchWrite(b *testing.B, chunk string) {
	term, err := New(Options{Cols: 120, Rows: 40})
	if err != nil {
		b.Fatal(err)
	}
	defer term.Close()
	data := []byte(strings.Repeat(chunk, (64<<10)/len(chunk)+1))
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		if _, err := term.Write(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWritePlain(b *testing.B) {
	benchWrite(b, "The quick brown fox jumps over the lazy dog, again and again.\r\n")
}

func BenchmarkWriteSGR(b *testing.B) {
	benchWrite(b, "\x1b[1;38;5;202mwarn\x1b[0m \x1b[38;2;10;200;30mok\x1b[0m \x1b[4mfile.go\x1b[24m:42\r\n")
}

func BenchmarkWriteUnicode(b *testing.B) {
	benchWrite(b, "日本語のテキスト émojis 🎉✨ and combining é marks\r\n")
}

func BenchmarkCallOverhead(b *testing.B) {
	term, err := New(Options{})
	if err != nil {
		b.Fatal(err)
	}
	defer term.Close()
	for b.Loop() {
		term.Size()
	}
}

func BenchmarkNew(b *testing.B) {
	for b.Loop() {
		term, err := New(Options{})
		if err != nil {
			b.Fatal(err)
		}
		term.Close()
	}
}
