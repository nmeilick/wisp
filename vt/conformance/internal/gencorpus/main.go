// Command gencorpus writes the recorded inputs in testdata/corpus: terminal
// output streams shaped like what real programs emit (colored listings, a
// full-screen editor, a shell with integration sequences, Unicode text, a
// scrollback flood). The streams are generated from a fixed seed, so running
// it again reproduces the same files.
//
//	go run ./internal/gencorpus testdata/corpus
package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	dir := "testdata/corpus"
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gens := map[string]func(*rand.Rand, *strings.Builder){
		"sgr.bin":        sgr,
		"unicode.bin":    unicode,
		"listing.bin":    listing,
		"fullscreen.bin": fullscreen,
		"shell.bin":      shell,
		"modes.bin":      modes,
		"flood.bin":      flood,
	}
	for name, gen := range gens {
		var b strings.Builder
		gen(rand.New(rand.NewPCG(1, uint64(len(name)))), &b)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(b.String()), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

var words = strings.Fields("alpha beta gamma delta build test deploy error warning ok main.go README.md src lib " +
	"vendor docs config.toml target release debug 1234 0x7f item value result pending done")

func word(r *rand.Rand) string { return words[r.IntN(len(words))] }

func sgr(r *rand.Rand, b *strings.Builder) {
	attrs := []string{"1", "2", "3", "4", "4:3", "4:2", "5", "7", "8", "9", "53", "21", "22", "23", "24", "27", "29"}
	for line := range 120 {
		for range 6 {
			switch r.IntN(5) {
			case 0:
				fmt.Fprintf(b, "\x1b[%sm", attrs[r.IntN(len(attrs))])
			case 1:
				fmt.Fprintf(b, "\x1b[38;5;%dm", r.IntN(256))
			case 2:
				fmt.Fprintf(b, "\x1b[48;2;%d;%d;%dm", r.IntN(256), r.IntN(256), r.IntN(256))
			case 3:
				fmt.Fprintf(b, "\x1b[%dm", 30+r.IntN(8)+60*r.IntN(2))
			case 4:
				fmt.Fprintf(b, "\x1b[58;5;%dm\x1b[4m", r.IntN(256))
			}
			b.WriteString(word(r) + " ")
		}
		if line%7 == 0 {
			b.WriteString("\x1b[0m")
		}
		b.WriteString("\x1b[K\r\n")
	}
	b.WriteString("\x1b[0m")
}

func unicode(r *rand.Rand, b *strings.Builder) {
	samples := []string{"日本語のテキスト", "한국어", "中文字符", "e\u0301", "a\u0308\u0323", "👍", "👩\u200d💻",
		"🇩🇪", "❤\ufe0f", "x\u200by", "ﬁ", "Ω≈ç√∫", "\u0627\u0644\u0639\u0631\u0628\u064a\u0629", "🏳️\u200d🌈"}
	for range 60 {
		for range 5 {
			b.WriteString(samples[r.IntN(len(samples))])
			b.WriteByte(' ')
		}
		// Long lines wrap; wide characters land on the last column.
		b.WriteString(strings.Repeat("界", r.IntN(50)))
		b.WriteString("\r\n")
	}
}

func listing(r *rand.Rand, b *strings.Builder) {
	colors := []string{"01;34", "01;32", "01;36", "00", "01;31", "40;33;01"}
	fmt.Fprintf(b, "total %d\r\n", r.IntN(100000))
	for range 200 {
		perm := []byte("-rwxr-xr-x")
		if r.IntN(4) == 0 {
			perm[0] = 'd'
		}
		fmt.Fprintf(b, "%s %3d user group %9d Dec %2d %02d:%02d \x1b[%sm%s-%s\x1b[0m\r\n",
			perm, 1+r.IntN(9), r.IntN(1<<24), 1+r.IntN(28), r.IntN(24), r.IntN(60),
			colors[r.IntN(len(colors))], word(r), word(r))
	}
}

func fullscreen(r *rand.Rand, b *strings.Builder) {
	b.WriteString("before editor\r\n\x1b[?1049h\x1b[?25l\x1b[H\x1b[2J")
	for y := 1; y < 24; y++ {
		fmt.Fprintf(b, "\x1b[%d;1H\x1b[34m~\x1b[0m", y)
	}
	b.WriteString("\x1b[24;1H\x1b[7m NORMAL  file.go  [+] \x1b[0m\x1b[K")
	b.WriteString("\x1b[1;23r") // scroll region above the status line
	for i := range 80 {
		fmt.Fprintf(b, "\x1b[%d;1H\x1b[K%4d \x1b[33mfunc\x1b[0m %s() { %s }", 1+r.IntN(23), i, word(r), word(r))
		switch r.IntN(6) {
		case 0:
			fmt.Fprintf(b, "\x1b[%d;1H\x1b[%dL", 1+r.IntN(23), 1+r.IntN(3))
		case 1:
			fmt.Fprintf(b, "\x1b[%d;1H\x1b[%dM", 1+r.IntN(23), 1+r.IntN(3))
		case 2:
			b.WriteString("\x1b[23;1H\n\n")
		case 3:
			fmt.Fprintf(b, "\x1b[%d;%dH\x1b[%dP\x1b[%d@", 1+r.IntN(23), 1+r.IntN(80), 1+r.IntN(5), 1+r.IntN(5))
		}
	}
	b.WriteString("\x1b[r\x1b[?25h\x1b[12;40H\x1b[5 q")
	b.WriteString("\x1b[?1049lafter editor\r\n")
}

func shell(r *rand.Rand, b *strings.Builder) {
	b.WriteString("\x1b]2;shell in ~/src\x07\x1b]7;file://host/home/user/src\x07")
	for i := range 40 {
		b.WriteString("\x1b]133;A\x07\x1b[32muser@host\x1b[0m:\x1b[34m~/src\x1b[0m$ \x1b]133;B\x07")
		cmd := word(r) + " " + word(r)
		b.WriteString(cmd + "\r\n\x1b]133;C\x07")
		for range r.IntN(6) {
			fmt.Fprintf(b, "\x1b]8;id=%d;https://example.com/%s\x1b\\%s\x1b]8;;\x1b\\\t%s\r\n", i, word(r), word(r), word(r))
		}
		if r.IntN(5) == 0 {
			b.WriteString("progress 10%\rprogress 50%\rprogress 100%\r\n")
		}
		if r.IntN(7) == 0 {
			b.WriteString("typo\b\b\b\bfixed\r\n")
		}
		fmt.Fprintf(b, "\x1b]133;D;%d\x07", r.IntN(3))
	}
	b.WriteString("\x1b]133;A\x07$ ")
}

func modes(r *rand.Rand, b *strings.Builder) {
	b.WriteString("\x1b#8") // DECALN fills the screen with E
	b.WriteString("\x1b[5;10H\x1b7\x1b[1;1Hsaved\x1b8restored")
	b.WriteString("\x1b(0lqqqqk\r\nx    x\r\nmqqqqj\x1b(B\r\n")
	b.WriteString("\x1b[?7lno wrap " + strings.Repeat("-", 100) + "\x1b[?7h\r\n")
	b.WriteString("\x1b[4hinsert\x1b[10Dmode\x1b[4l\r\n")
	b.WriteString("\x1b[?6h\x1b[3;20r\x1b[1;1Horigin\x1b[?6l\x1b[r")
	b.WriteString("\x1b[3gtab\x1bH\tset\x1b[g\r\n\t\ttabs\r\n")
	b.WriteString("x\x1b[10brepeat\r\n")
	b.WriteString("\x1b[2;3;4;5;6$z") // erase a rectangle
	b.WriteString("\x1b[?2004h\x1b[?1000h\x1b[?1006h\x1b[>1u\x1b[?2026h\x1b[?2026l")
	for range 30 {
		fmt.Fprintf(b, "\x1b[%d;%dH%s\x1b[%dX", 1+r.IntN(24), 1+r.IntN(80), word(r), r.IntN(4))
	}
	b.WriteString("\x1b[J\x1b[1K\x1b[2K\x1b[H\x1b[3S\x1b[2T\x1bD\x1bM\x1bE")
}

func flood(r *rand.Rand, b *strings.Builder) {
	for i := range 4000 {
		fmt.Fprintf(b, "[%05d] \x1b[3%dm%s\x1b[0m %s %s %d\r\n", i, r.IntN(8), word(r), word(r), word(r), r.IntN(1e6))
	}
}
