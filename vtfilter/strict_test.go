package vtfilter

import (
	"strings"
	"testing"
)

// TestStrict covers what playing someone else's recording keeps and removes.
func TestStrict(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain \x1b[1;31mred\x1b[0m", "plain \x1b[1;31mred\x1b[0m"},
		{"a\x1b[6nb\x1b[cc\x1b[>0cd\x1b[14te", "abcde"},
		{"a\x1b[?2026$pb\x1b[>qc\x1b[?ud\x1bZe", "abcde"},
		{"\x1b]0;title\x07\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\", "\x1b]0;title\x07\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\"},
		{"a\x1b]52;c;aGk=\x07b\x1b]11;?\x1b\\c", "abc"},
		{"a\x1bP+q544e\x1b\\b\x1b_Gkitty\x1b\\c", "abc"},
		{"\x1b(B\x1b7\x1b8", "\x1b(B\x1b7\x1b8"},
		{"a\x1b]52;c;" + string(make([]byte, 5000)) + "\x07b", "ab"},
		// C0 controls inside a sequence run without ending it, as in a terminal's parser.
		{"a\x1b\n]52;c;aGk=\x07b\x1b\n[6nc", "a\nb\nc"},
		{"a\x1b[\x07?ub\x1b[\x07>qc\x1b[1;\r2Hd", "a\x07b\x07c\r\x1b[1;2Hd"},
		// C1 controls as UTF-8 act as their ESC forms, raw C1 bytes become U+FFFD; other characters stay whole.
		{"a\u009b6nb\u009d52;c;x\x07c\x9b6n\u00e9\u00a0\u20ac", "abc\ufffd6n\u00e9\u00a0\u20ac"},
		{"a\x1b[1;1;1;1;1;1*yb\x1b[?4mc\x1b[1$wd\x1b[2$ue", "abcde"},
		// ESC, CAN, and SUB end a sequence with intermediates; bytes above ASCII inside a sequence do not end it.
		{"a\x1b(\x1b[6nb\x1b#\x18[6nc", "ab[6nc"},
		{"a\x1b\xffZb\x1b[\xc3\xa96nc\x1b(\xffBd", "abc\x1b(Bd"},
		{"a\x1b(" + strings.Repeat(" ", 100) + "Bb", "a\x1b(" + strings.Repeat(" ", 100) + "Bb"},
		// C1 controls end a kept OSC as they would in a terminal that runs them; character set changes, ENQ, reporting modes, and xterm's reports.
		{"a\x1b]0;x\xc2\x9c\xc2\x9b6n\x07b\x1b]2;x\x9c\x07c\x1b]2;caf\xc3\xa9\x07d",
			"a\x1b]0;x\x1b\\\x07b\x1b]2;x\ufffd\x07c\x1b]2;caf\xc3\xa9\x07d"},
		{"a\x1b%G\x1b%@b\x1b G\x1b(Bc", "ab\x1b(Bc"},
		{"a\x05b\x1b[\x05?2048hc\x1b[?1;02048:1;25hd\x1b[?25he\x1b[#Rf\x1b[1#|g\x1b[1'|h", "abc\x1b[?25hd\x1b[?25hefgh"},
		{"a\x1b[?1049;2048;25hb\x1b[?2048:1;1hc", "a\x1b[?1049;25hbc"},
		// Keyboard protocol, modifyOtherKeys, mouse, focus, and locator reporting would outlast the output.
		{"a\x1b[>1ub\x1b[=5;1uc\x1b[<ud\x1b[>4;2me\x1b[?1000;1006;1049hf\x1b[?1004hg\x1b[1;1'zh\x1b[1'{i\x1b[?1002;1049sj\x1b[?2048;1000rk",
			"abcde\x1b[?1049hfghi\x1b[?1049sjk"},
		{"a\x1b[;?2048hb\x1b[;20;4hc\x1b[20;?2048hd\x1b[20;?1000he\x1b[?25;1000:?hf", "ab\x1b[;4hcdef"},
		{"a\x1b=b\x1b>c\x1b[?1;66;1007;2004;9001;25hd\x1b[20;4he\x1b[20lf", "abc\x1b[?25hd\x1b[4hef"},
	}
	for _, tc := range cases {
		whole := filterChunks(New(Options{Strict: true}), tc.in)
		var chunks []string
		for i := range len(tc.in) {
			chunks = append(chunks, tc.in[i:i+1])
		}
		bytewise := filterChunks(New(Options{Strict: true}), chunks...)
		if whole != tc.want || bytewise != tc.want {
			t.Errorf("%q -> %q (byte by byte %q), want %q", tc.in, whole, bytewise, tc.want)
		}
	}
}

// TestStrictLinksAndCounts covers the hyperlink scheme allowlist and the bound on numbers in control sequences.
func TestStrictLinksAndCounts(t *testing.T) {
	const end = "\x1b]8;;\x1b\\"
	cases := []struct {
		schemes  []string
		in, want string
	}{
		{nil, "\x1b]8;;javascript:alert(1)\x1b\\x\x1b]8;;\x1b\\", end + "x" + end},
		{nil, "\x1b]8;id=1;data:text/html,x\x07y\x1b]8;;\x07", end + "y\x1b]8;;\x07"},
		{nil, "\x1b]8;;foo:bar\x07a\x1b]8;;nope\x07b\x1b]8;;\x01java\x02script:x\x07c", end + "a" + end + "b" + end + "c"},
		{nil, "\x1b]8;;HTTPS://x\x07a\x1b]8;;mailto:a@b\x07b\x1b]8;;file:///tmp\x07c",
			"\x1b]8;;HTTPS://x\x07a\x1b]8;;mailto:a@b\x07b\x1b]8;;file:///tmp\x07c"},
		{[]string{"SSH"}, "\x1b]8;;ssh://h\x07a\x1b]8;;http://x\x07b", "\x1b]8;;ssh://h\x07a" + end + "b"},
		{[]string{}, "\x1b]8;;http://x\x07a\x1b]0;t\x07", end + "a\x1b]0;t\x07"},
		{nil, "a\x1b[99999bb\x1b[10000bc\x1b[1;123456789Hd", "a\x1b[10000bb\x1b[10000bc\x1b[1;10000Hd"},
		{nil, "\x1b[0000000005b\x1b[38:2::99999:0:0m\x1b[4294967296@\x1b[38:2:1:2:3m",
			"\x1b[5b\x1b[38:2::10000:0:0m\x1b[10000@\x1b[38:2:1:2:3m"},
	}
	for _, tc := range cases {
		o := Options{Strict: true, LinkSchemes: tc.schemes}
		whole := filterChunks(New(o), tc.in)
		var chunks []string
		for i := range len(tc.in) {
			chunks = append(chunks, tc.in[i:i+1])
		}
		bytewise := filterChunks(New(o), chunks...)
		if whole != tc.want || bytewise != tc.want {
			t.Errorf("%q -> %q (byte by byte %q), want %q", tc.in, whole, bytewise, tc.want)
		}
	}
	// Live streams that filter only queries and the clipboard pass counts as the program wrote them.
	if got := filterChunks(New(Options{Queries: true, Clipboard: true}), "\x1b[99999b"); got != "\x1b[99999b" {
		t.Errorf("queries mode changed a count: %q", got)
	}
}
