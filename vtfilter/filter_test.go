package vtfilter

import (
	"bytes"
	"math/rand/v2"
	"strings"
	"testing"
)

func filterChunks(f *Filter, chunks ...string) string {
	var out []byte
	for _, c := range chunks {
		out = append(out, f.Feed([]byte(c))...)
	}
	return string(out)
}

func TestFilterRemovesQueries(t *testing.T) {
	passing := "\x1b[>1u\x1b[<u\x1b]0;title\x07\x1b]2;?\x07\x1b[2 q\x1b>\x1b(B\x1b[?h\x1b[1;1;5;5;1$t\x1b[3 t"
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{"vim start", []string{"\x1b[chi\x1bP+q4D73\x1b\\\x1b[22;0t\x1b[?1049h\x1b[31mx\x1b[0m\x1b[23;0t\x1b[?1004l\x1b[c"},
			"hi\x1b[22;0t\x1b[?1049h\x1b[31mx\x1b[0m\x1b[23;0t\x1b[?1004l"},
		{"queries", []string{"\x1b[6n\x1b[?u\x1b[>q\x1b[?2026$p\x1b[18t\x1b]11;?\x07\x1b]4;1;?\x1b\\\x1b_Gi=1,a=q;\x1b\\\x1bZ\x1b]21;foreground=?\x07ok"}, "ok"},
		{"kitty clipboard", []string{"\x1b]5522;type=read\x1b\\\x1b]5522;type=write\x07\x1b]72;t=q\x1b\\ok"}, "ok"},
		{"not queries", []string{passing}, passing},
		{"reporting modes", []string{"\x1b[?2048h\x1b[?1049;2048;2004h\x1b[?2031l\x1b[?2048s\x1b[?5522h\x1b[?2048\rh"}, "\x1b[?1049;2004h\r"},
		{"aborted", []string{"a\x1b[6\x18n\x1b[6\rnb\x1b[6\xc2\x9b6n"}, "an\rb"},
		{"values", []string{"\x1b[?02048h\x1b[?2048:1h\x1b[?1049;02031h\x1b[022;0t"}, "\x1b[?1049h\x1b[022;0t"},
		{"C1", []string{"\xc2\x9b6nok\xc2\x9d11;?\xc2\x9cok\x9b6n"}, "okok\xef\xbf\xbd6n"},
		{"ENQ", []string{"a\x05b\x1b[6\x05n"}, "ab"},
		{"split", []string{"a\x1b", "[", "c", "b\x1b[3", "1mc", "\x1b]11;", "?\x1b", "\\x"}, "ab\x1b[31mcx"},
		{"RIS", []string{"a\x1bcb"}, "a\x1b[!p\x1b[0m\x1b[H\x1b[2Jb"},
		{"DCS", []string{"\x1bP1$qm\x1b\\\x1bP0+q544e\x1b\\\x1bP0;1q#0\x1b\\ok"}, "\x1bP0;1q#0\x1b\\ok"},
		{"iTerm2", []string{"\x1b]1337;RequestUpload=format=tgz\x07\x1b]1337;ReportVariable=abc\x07\x1b]1337;SetUserVar=a=b\x07"}, "\x1b]1337;SetUserVar=a=b\x07"},
		{"clipboard read", []string{"\x1b]52;c;?\x07\x1b]52;c;aGk=\x07"}, "\x1b]52;c;aGk=\x07"},
		{"xterm reports", []string{"a\x1b[#Sb\x1b[1\"vc\x1b[&ud\x1bP+Q6e616d65\x1b\\e\x1b[#Rf\x1b[1#|g\x1b[1'|h"}, "abcdefgh"},
		{"high bytes", []string{"a\x1b\xffZb\x1b\xc3\xa9[6nc\x1b[\xff?2048hd"}, "abcd"},
		{"padding", []string{"a\x1b" + strings.Repeat("\r", 300) + "[6nb"}, "a" + strings.Repeat("\r", 300) + "[6nb"},
	}
	for _, c := range cases {
		if got := filterChunks(New(Options{Queries: true}), c.chunks...); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestFilterStripsClipboard(t *testing.T) {
	f := New(Options{Clipboard: true})
	got := filterChunks(f, "hi\x1b[c\x1bc\x1b]0;title\x07\x1b]52;c;aGVsbG8=\x07\xc2\x9d52;c;d29ybGQ=\xc2\x9c\x1b]5522;type=write\x1b\\ok")
	if want := "hi\x1b[c\x1bc\x1b]0;title\x07ok"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	big := strings.Repeat("A", MaxPending+16)
	if got := filterChunks(f, "\x1b]52;c;", big, "\x07after"); got != "after" {
		t.Errorf("oversized write: got %q", got)
	}
	got = filterChunks(f, "a\x1b\x1b]52;c;c2VjcmV0\x07b\x1b\r\x1b]52;c;c2VjcmV0\x1b\\c")
	if got != "ab\rc" {
		t.Errorf("double ESC: got %q", got)
	}
	got = filterChunks(f, "x\x1b]000000000000000000052;c;aGVsbG8=\x07y\x9d52;c;c2VjcmV0\x07z")
	if got != "xyz" {
		t.Errorf("leading zeros and raw C1: got %q", got)
	}
	if got := filterChunks(f, "a\x1b]1337;Copy=:aGk=\x07b\x1b]1337;SetMark\x07"); got != "ab\x1b]1337;SetMark\x07" {
		t.Errorf("iTerm2 copy: got %q", got)
	}
	if got := filterChunks(New(Options{Queries: true, Clipboard: true}), "\x1b]52;c;aGk=\x07\x1b]1337;Copy=:aGk=\x07ok"); got != "ok" {
		t.Errorf("both: got %q", got)
	}
}

// TestFilterSplitInvariant checks that the result never depends on how the output is split.
func TestFilterSplitInvariant(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	alphabet := "\x1b\x1b\x1b[[]P_\\?;>=$%12046ctnhpqux\x07\x18\x05\r\xc2\xc2\x9b\x9c\xa2abc"
	for _, mode := range [][2]bool{{true, false}, {false, true}, {true, true}} {
		for range 50 {
			var b bytes.Buffer
			for range 400 {
				if r.IntN(300) == 0 {
					b.WriteString(strings.Repeat("1", r.IntN(MaxPending+4096)))
				} else {
					b.WriteByte(alphabet[r.IntN(len(alphabet))])
				}
			}
			s := b.String()
			whole := filterChunks(New(Options{Queries: mode[0], Clipboard: mode[1]}), s)
			var chunks []string
			for at := 0; at < len(s); {
				limit := 8
				if r.IntN(8) == 0 {
					limit = 8192
				}
				n := min(len(s)-at, 1+r.IntN(limit))
				chunks = append(chunks, s[at:at+n])
				at += n
			}
			if split := filterChunks(New(Options{Queries: mode[0], Clipboard: mode[1]}), chunks...); split != whole {
				t.Fatalf("mode %v: split output differs from whole output for %q", mode, s)
			}
		}
	}
}
