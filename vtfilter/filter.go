// Package vtfilter removes from terminal output what must not reach a terminal on its own: queries that make the
// terminal answer (the answer would arrive as typed input), clipboard operations, and the modes that make a terminal
// send reports. Attach streams (AttachOptions.FilterQueries and FilterStrict) and recording playback use it, and a
// host program can run the same rules on the receiving side, before output from a session reaches a real terminal:
//
//	f := vtfilter.New(vtfilter.Options{Strict: true})
//	for {
//		frame, err := att.Recv(ctx)
//		// ...
//		if out, ok := frame.(api.Output); ok {
//			os.Stdout.Write(f.Feed(out.Data))
//		}
//	}
//
// Three profiles exist: Clipboard alone removes only clipboard operations; Queries also removes queries and
// reporting modes; Strict, for output from someone the viewer need not trust, keeps of all strings only titles and
// hyperlinks and removes what would change how the terminal sends input. A Filter keeps state across chunks, so one
// Filter serves one stream; call Reset when the stream starts a fresh picture.
//
// The API (Filter, New, Options, NewWriter, MaxPending) is stable; what each profile removes may grow as terminals
// learn new queries, and never shrinks.
package vtfilter

import (
	"bytes"
	"io"
	"slices"
	"strconv"
	"strings"
)

// Filter removes what a terminal must not see from output, chunk by chunk. With queries set it
// keeps a viewer's terminal from talking back to the program: wisp already answers every query the program sends,
// so a terminal that answered too would send its replies to the program a second time. It removes queries, ENQ,
// window reports, kitty graphics, kitty clipboard and drag and drop requests, and the modes that make a terminal send
// reports on its own (2031, 2048, 5522); a full reset (RIS) becomes a soft reset and a cleared screen, which keep
// the terminal's history. With clipboard set it removes OSC 52 and OSC 5522 clipboard operations; with only
// clipboard set every other byte passes untouched.
//
// Sequences are delimited the way a terminal's parser delimits them: control characters inside a sequence are
// executed without ending it, CAN and SUB abort it, ESC starts a new one, and strings (OSC, DCS, APC, PM, SOS) end
// with ST, an OSC also with BEL. An aborted sequence is dropped apart from the control characters it carried, so it
// cannot join what follows a removed query. Parameters are compared by value, as a terminal reads them.
//
// In query mode the client is assumed to decode UTF-8: encoded C1 introducers and ST become their ESC forms and are
// filtered like them, a raw C1 byte becomes U+FFFD, and character set changes that could leave UTF-8 are removed.
// The result never depends on how the output was split into chunks.
type Filter struct {
	queries   bool
	clipboard bool
	strict    bool
	schemes   []string // strict: the URI schemes a hyperlink may use, lower case

	pending   []byte
	scanned   int
	oversized *oversized
	utf8Left  int
	utf8Min   byte
	utf8Max   byte
	heldC2    bool
}

// MaxPending bounds an unfinished sequence. Anything but a string is aborted there; a string that would be removed is
// discarded up to its end, any other string is passed on up to its end.
const MaxPending = 64 * 1024

var reportingModes = []uint32{2031, 2048, 5522}

// inputModes change what the terminal sends as input: cursor and keypad keys (1, 66, 67), mouse reporting in all its
// encodings, focus events, alternate scroll (1007), meta and key variants (1035 to 1039, 1050 to 1053, 1060, 1061),
// bracketed paste (2004), Windows Terminal's win32 input (9001), and mintty's escape key (7727).
var inputModes = []uint32{1, 9, 66, 67, 1000, 1001, 1002, 1003, 1004, 1005, 1006, 1007, 1015, 1016, 1035, 1036, 1037,
	1038, 1039, 1050, 1051, 1052, 1053, 1060, 1061, 2004, 7727, 9001}

const replacementChar = "\xef\xbf\xbd"

type oversized struct {
	intro  byte // only an OSC ends with BEL
	passed bool // passed on rather than discarded
	esc    bool // the previous chunk ended in ESC
}

// Options choose what a Filter removes.
type Options struct {
	// Queries removes queries, ENQ, window reports, kitty graphics, kitty clipboard and drag and drop requests, and
	// the modes that make a terminal send reports on its own; a full reset (RIS) becomes a soft reset and a cleared
	// screen.
	Queries bool
	// Clipboard removes OSC 52 and OSC 5522 clipboard operations.
	Clipboard bool
	// Strict, for output from someone else such as a recording, also keeps only titles and hyperlinks of all strings
	// (OSC, DCS, APC, PM, SOS) and removes keyboard protocol changes and mouse, focus, and locator reporting, which
	// would change how the terminal sends input after the output ends. It implies Queries and Clipboard. It also
	// lowers every number in a control sequence that passes to at most MaxStrictParam, so a repeat (REP) or a count
	// cannot make the terminal do a near endless amount of work, and keeps only hyperlinks whose URI scheme
	// LinkSchemes allows: a link with another scheme keeps its text and loses the link.
	Strict bool
	// LinkSchemes, with Strict, lists the URI schemes a hyperlink (OSC 8) may use, compared without case; nil means
	// DefaultLinkSchemes.
	LinkSchemes []string
}

// MaxStrictParam is the largest number Strict lets through in a control sequence's parameters.
const MaxStrictParam = 10000

// DefaultLinkSchemes returns the URI schemes Strict allows in hyperlinks when Options.LinkSchemes is nil.
func DefaultLinkSchemes() []string { return []string{"http", "https", "file", "mailto"} }

// New returns a filter.
func New(o Options) *Filter {
	f := &Filter{queries: o.Queries || o.Strict, clipboard: o.Clipboard || o.Strict, strict: o.Strict}
	if o.Strict {
		schemes := o.LinkSchemes
		if schemes == nil {
			schemes = DefaultLinkSchemes()
		}
		for _, s := range schemes {
			f.schemes = append(f.schemes, strings.ToLower(s))
		}
	}
	f.Reset()
	return f
}

// Active reports whether the filter changes anything at all.
func (f *Filter) Active() bool { return f.queries || f.clipboard }

// Reset clears the parser state, for a fresh picture after a reset frame.
func (f *Filter) Reset() {
	f.pending = f.pending[:0]
	f.scanned = 1
	f.oversized = nil
	f.utf8Left = 0
	f.utf8Min, f.utf8Max = 0x80, 0xbf
	f.heldC2 = false
}

// Idle reports whether the filter holds nothing back: no unfinished sequence, string, or character. A fresh filter
// started where an idle one stands filters what follows exactly as it does.
func (f *Filter) Idle() bool { return f.idle() }

func (f *Filter) idle() bool {
	return len(f.pending) == 0 && f.oversized == nil && f.utf8Left == 0 && !f.heldC2
}

// Feed filters the next chunk of output.
func (f *Filter) Feed(chunk []byte) []byte {
	if !f.queries && !f.clipboard && f.idle() {
		return chunk
	}
	if !f.queries {
		return f.feedClipboardOnly(chunk)
	}
	var out []byte
	input := f.decode(chunk)
	if f.oversized != nil {
		input = input[f.skipOversized(&out, input, true):]
	}
	if len(f.pending) > 0 {
		f.pending = append(f.pending, input...)
		n, ok := f.resolve(&out, f.pending, f.scanned)
		if !ok {
			return out
		}
		input = slices.Clone(f.pending[n:])
		f.pending = f.pending[:0]
	}
	for i := 0; i < len(input); {
		if f.oversized != nil {
			i += f.skipOversized(&out, input[i:], true)
			continue
		}
		if input[i] != 0x1b {
			end := bytes.IndexByte(input[i:], 0x1b)
			if end < 0 {
				end = len(input)
			} else {
				end += i
			}
			out = appendText(out, input[i:end])
			i = end
			continue
		}
		n, ok := f.resolve(&out, input[i:], 1)
		if !ok {
			f.pending = append(f.pending, input[i:]...)
			break
		}
		i += n
	}
	return out
}

// feedClipboardOnly keeps every byte except OSC 52 and OSC 5522, also in their C1 forms.
func (f *Filter) feedClipboardOnly(chunk []byte) []byte {
	norm := make([]byte, 0, len(chunk)+1)
	for _, c := range chunk {
		if f.heldC2 {
			f.heldC2 = false
			switch {
			case c == 0x9d:
				norm = append(norm, 0x1b, ']')
				continue
			case c == 0x9c:
				norm = append(norm, 0x1b, '\\')
				continue
			case c >= 0x80 && c <= 0xbf:
				norm = append(norm, 0xc2, c)
				continue
			default:
				norm = append(norm, 0xc2)
			}
		}
		norm = f.utf8Step(norm, c, false)
	}
	var out []byte
	input := norm
	if f.oversized != nil {
		input = input[f.skipOversized(&out, input, false):]
	}
	if len(f.pending) > 0 {
		f.pending = append(f.pending, input...)
		n, ok := f.resolveClipboardOnly(&out, f.pending, f.scanned)
		if !ok {
			return out
		}
		input = slices.Clone(f.pending[n:])
		f.pending = f.pending[:0]
	}
	for i := 0; i < len(input); {
		if f.oversized != nil {
			i += f.skipOversized(&out, input[i:], false)
			continue
		}
		if input[i] != 0x1b {
			end := bytes.IndexByte(input[i:], 0x1b)
			if end < 0 {
				end = len(input)
			} else {
				end += i
			}
			out = append(out, input[i:end]...)
			i = end
			continue
		}
		n, ok := f.resolveClipboardOnly(&out, input[i:], 1)
		if !ok {
			f.pending = append(f.pending, input[i:]...)
			break
		}
		i += n
	}
	return out
}

// utf8Step follows UTF-8 through one byte that is not held as a possible C1 control. In query mode a stray
// continuation byte that could act as a C1 control becomes U+FFFD; in clipboard mode only the C1 OSC and ST become
// their ESC forms.
func (f *Filter) utf8Step(out []byte, c byte, queries bool) []byte {
	switch {
	case c >= 0x80 && c <= 0xbf:
		if f.utf8Left > 0 && c >= f.utf8Min && c <= f.utf8Max {
			f.utf8Left--
			f.utf8Min, f.utf8Max = 0x80, 0xbf
			return append(out, c)
		}
		f.utf8Left = 0
		switch {
		case queries && c <= 0x9f:
			return append(out, replacementChar...)
		case !queries && c == 0x9d:
			return append(out, 0x1b, ']')
		case !queries && c == 0x9c:
			return append(out, 0x1b, '\\')
		}
		return append(out, c)
	case c == 0xc2:
		f.utf8Left = 0
		f.heldC2 = true
		return out
	case c >= 0xc3 && c <= 0xf4:
		switch {
		case c < 0xe0:
			f.utf8Left = 1
		case c < 0xf0:
			f.utf8Left = 2
		default:
			f.utf8Left = 3
		}
		f.utf8Min, f.utf8Max = 0x80, 0xbf
		switch c {
		case 0xe0:
			f.utf8Min = 0xa0
		case 0xf0:
			f.utf8Min = 0x90
		case 0xed:
			f.utf8Max = 0x9f
		case 0xf4:
			f.utf8Max = 0x8f
		}
		return append(out, c)
	default:
		f.utf8Left = 0
		return append(out, c)
	}
}

// decode makes a chunk well-behaved for a UTF-8 terminal: encoded C1 introducers and ST become their ESC forms, and
// raw C1 bytes become U+FFFD.
func (f *Filter) decode(chunk []byte) []byte {
	out := make([]byte, 0, len(chunk)+1)
	for _, c := range chunk {
		if f.heldC2 {
			f.heldC2 = false
			switch {
			case c == 0x90 || c == 0x98 || (c >= 0x9a && c <= 0x9f):
				out = append(out, 0x1b, c-0x40)
				continue
			case c >= 0x80 && c <= 0xbf:
				out = append(out, 0xc2, c)
				continue
			default:
				out = append(out, 0xc2)
			}
		}
		out = f.utf8Step(out, c, true)
	}
	return out
}

// resolve filters the escape sequence at the start of seq into out and returns its length; false while it
// continues past the end.
func (f *Filter) resolve(out *[]byte, seq []byte, from int) (int, bool) {
	kind, n := scanSeq(seq, from)
	switch kind {
	case scanComplete, scanAborted:
		f.emit(out, seq[:n], kind == scanComplete)
		return n, true
	case scanOversized:
		clean := splitControls(out, seq[:n])
		body := ignoredRemoved(clean[2:])
		passed := !f.strict && !removedString(clean[1], body, false, f.clipboard)
		if passed {
			*out = append(*out, clean...)
		}
		f.oversized = &oversized{intro: clean[1], passed: passed}
		return n, true
	default:
		f.scanned = n
		return 0, false
	}
}

func (f *Filter) resolveClipboardOnly(out *[]byte, seq []byte, from int) (int, bool) {
	k := introIndex(seq)
	if k >= maxIntro {
		// Bound the pending bytes and drop the leading ESC, so padding cannot hide an OSC 52 behind it.
		*out = append(*out, seq[1:k]...)
		return k, true
	}
	if k >= len(seq) {
		f.scanned = len(seq)
		return 0, false
	}
	if seq[k] != ']' {
		if seq[k] == 0x1b {
			// Another ESC aborted the first: keep only the controls between, so stripping what the second starts
			// cannot splice the dangling ESC onto the bytes after it.
			*out = append(*out, seq[1:k]...)
			return k, true
		}
		*out = append(*out, seq[:k+1]...)
		return k + 1, true
	}
	kind, n := scanSeq(seq, from)
	switch kind {
	case scanComplete:
		if !(f.clipboard && isClipboardOSC(seq[:n], true)) {
			*out = append(*out, seq[:n]...)
		}
		return n, true
	case scanAborted:
		if !f.clipboard || !isClipboardOSC(seq[:n], false) {
			*out = append(*out, seq[:n]...)
		}
		return n, true
	case scanOversized:
		drop := f.clipboard && isClipboardOSC(seq[:n], false)
		if !drop {
			*out = append(*out, seq[:n]...)
		}
		f.oversized = &oversized{intro: ']', passed: !drop}
		return n, true
	default:
		f.scanned = n
		return 0, false
	}
}

// skipOversized discards or passes on the rest of an oversized string and returns where its terminator ends, or
// len(b) while it continues.
func (f *Filter) skipOversized(out *[]byte, b []byte, text bool) int {
	cut := f.oversized
	escBefore := cut.esc
	j := 0
	if !escBefore {
		j = len(b)
		for at, c := range b {
			if (c == 0x07 && cut.intro == ']') || c == 0x18 || c == 0x1a || c == 0x1b {
				j = at
				break
			}
		}
		if cut.passed {
			if text {
				*out = appendText(*out, b[:j])
			} else {
				*out = append(*out, b[:j]...)
			}
		}
		if j == len(b) {
			return j
		}
		if b[j] != 0x1b {
			// BEL ends an OSC; CAN and SUB abort the string.
			if cut.passed {
				*out = append(*out, b[j])
			}
			f.oversized = nil
			return j + 1
		}
		j++
		cut.esc = true
	}
	if j == len(b) {
		return j
	}
	passed := cut.passed
	f.oversized = nil
	// ST ends the string. Any other ESC starts a new sequence, which ends the string for a terminal too.
	if passed {
		*out = append(*out, 0x1b, '\\')
	}
	if b[j] == '\\' {
		return j + 1
	}
	if !escBefore {
		return j - 1
	}
	f.pending = append(f.pending, 0x1b)
	f.scanned = 1
	return j
}

// emit appends a delimited sequence to out, or only the control characters a terminal executes inside it when the
// sequence is removed or aborted.
func (f *Filter) emit(out *[]byte, seq []byte, complete bool) {
	s := splitControls(out, seq)
	if !complete || len(s) < 2 {
		return
	}
	switch s[1] {
	case '[':
		if f.strict {
			s = clampParams(s)
		}
		emitCSI(out, s, f.strict)
		return
	case ']', 'P', '_', '^', 'X':
		body := ignoredRemoved(stringBody(s))
		if f.strict && !(s[1] == ']' && isTitleOrLink(body)) || removedString(s[1], body, true, f.clipboard) {
			return
		}
		if f.strict && !f.linkAllowed(body) {
			// The text keeps going, without this link or the one before it.
			*out = append(*out, "\x1b]8;;\x1b\\"...)
			return
		}
	case '%':
		// A character set change could leave UTF-8.
		return
	case ' ':
		if len(s) == 3 && s[2] == 'G' { // S8C1T: 8-bit C1 responses
			return
		}
	case 'Z':
		if len(s) == 2 { // DECID
			return
		}
	case '=', '>':
		if f.strict && len(s) == 2 { // DECKPAM, DECKPNM: what the keypad sends
			return
		}
	case 'c':
		if len(s) == 2 {
			// RIS: some terminals clear their scrollback on it.
			*out = append(*out, "\x1b[!p\x1b[0m\x1b[H\x1b[2J"...)
			return
		}
	}
	*out = append(*out, s...)
}

// appendText appends text outside sequences, without ENQ, which makes many terminals send an answerback message.
func appendText(out, text []byte) []byte {
	for {
		i := bytes.IndexByte(text, 0x05)
		if i < 0 {
			return append(out, text...)
		}
		out = append(out, text[:i]...)
		text = text[i+1:]
	}
}

type scanKind int

const (
	scanComplete   scanKind = iota // the sequence's length
	scanAborted                    // the length a terminal discards: cut short by CAN, SUB, ESC, or a stray byte
	scanOversized                  // a string that reached MaxPending unfinished
	scanIncomplete                 // the sequence continues past the end; scanning resumes at the index
)

func isString(intro byte) bool { return strings.IndexByte("]P_^X", intro) >= 0 }

// isExecuted reports a control character a terminal executes in the middle of a sequence without ending it.
func isExecuted(c byte) bool { return (c < 0x20 && c != 0x18 && c != 0x1a && c != 0x1b) || c == 0x7f }

// introIndex returns the index of the byte after ESC that decides the sequence's kind. A terminal ignores bytes above
// ASCII inside a sequence, so they neither decide nor end it.
//
// It stops at maxIntro, where the sequence is aborted: no real output pads a sequence that much, and a bound keeps a
// sequence fed in tiny chunks from being rescanned at quadratic cost.
func introIndex(s []byte) int {
	k := 1
	for k < len(s) && k < maxIntro && (isExecuted(s[k]) || s[k] >= 0x80) {
		k++
	}
	return k
}

// maxIntro bounds the controls and other bytes a terminal ignores between ESC and the byte that decides the sequence.
const maxIntro = 256

// scanSeq delimits the escape sequence at the start of s, scanning from index from (at least 1). Only the bytes
// decide the result, never where s ends.
func scanSeq(s []byte, from int) (scanKind, int) {
	k := introIndex(s)
	if k >= maxIntro {
		return scanAborted, k
	}
	var intro byte
	if k < len(s) {
		intro = s[k]
	}
	str := isString(intro)
	j := from
	for ; j < len(s); j++ {
		if j >= MaxPending {
			if str && j > k {
				return scanOversized, j
			}
			return scanAborted, j
		}
		c := s[j]
		switch {
		case c == 0x18 || c == 0x1a:
			return scanAborted, j + 1
		case c == 0x1b:
			if str && j > k {
				if j+1 >= len(s) {
					return scanIncomplete, j
				}
				if s[j+1] == '\\' {
					return scanComplete, j + 2
				}
			}
			return scanAborted, j
		case c == 0x07:
			if intro == ']' && j > k {
				return scanComplete, j + 1
			}
		case c < 0x20 || c == 0x7f:
		default:
			if str && j > k {
				continue
			}
			if c >= 0x80 {
				continue
			}
			if j == k && (str || c == '[') {
				continue
			}
			limit := byte(0x2f)
			if intro == '[' && j > k {
				limit = 0x3f
			}
			if c >= 0x20 && c <= limit {
				continue
			}
			return scanComplete, j + 1
		}
	}
	return scanIncomplete, j
}

// splitControls appends the controls a terminal executes inside seq to out and returns the sequence without them.
// ENQ and DEL are dropped, and so are CAN and SUB, which only abort.
func splitControls(out *[]byte, seq []byte) []byte {
	k := introIndex(seq)
	str := k < len(seq) && isString(seq[k])
	clean := []byte{0x1b}
	for i := 1; i < len(seq); i++ {
		c := seq[i]
		if (i < k || !str) && isExecuted(c) {
			if c != 0x7f && c != 0x05 {
				*out = append(*out, c)
			}
		} else if (i < k || !str) && c >= 0x80 {
			// Ignored by the terminal; dropping it keeps the sequence the same for terminals that would not ignore it.
		} else if c != 0x18 && c != 0x1a && c != 0x05 {
			clean = append(clean, c)
		}
	}
	return clean
}

// ignoredRemoved returns text without the controls a terminal ignores inside a string.
func ignoredRemoved(text []byte) []byte {
	kept := make([]byte, 0, len(text))
	for _, c := range text {
		if c >= 0x20 && c != 0x7f {
			kept = append(kept, c)
		}
	}
	return kept
}

func stringBody(s []byte) []byte {
	body := s[2:]
	if bytes.HasSuffix(body, []byte("\x1b\\")) {
		return body[:len(body)-2]
	}
	if bytes.HasSuffix(body, []byte{0x07}) {
		return body[:len(body)-1]
	}
	return body
}

// removedString reports whether a string is removed. body follows the introducer without the terminator; an
// incomplete string is judged by what has arrived.
func removedString(intro byte, body []byte, complete, clipboard bool) bool {
	switch intro {
	case '_':
		return true
	case 'P':
		// A terminal reads parameters first and picks the request by what follows them.
		rest := bytes.TrimLeft(body, "0123456789:;<=>?")
		return (!complete && len(rest) < 2) || bytes.HasPrefix(rest, []byte("+q")) || bytes.HasPrefix(rest, []byte("+Q")) ||
			bytes.HasPrefix(rest, []byte("$q"))
	case ']':
		if complete {
			return isOSCQuery(body, clipboard)
		}
		return oscQueryPrefix(body, clipboard)
	}
	return false
}

// linkAllowed reports whether an OSC body that is no hyperlink, a hyperlink's end (an empty URI), or a hyperlink
// whose URI scheme the filter allows.
func (f *Filter) linkAllowed(body []byte) bool {
	semi := bytes.IndexByte(body, ';')
	if n, ok := paramValue(body[:max(semi, 0)]); semi < 0 || !ok || n != 8 {
		return true
	}
	// OSC 8 ; params ; URI
	rest := body[semi+1:]
	semi = bytes.IndexByte(rest, ';')
	if semi < 0 {
		return false
	}
	uri := rest[semi+1:]
	if len(uri) == 0 {
		return true
	}
	colon := bytes.IndexByte(uri, ':')
	if colon <= 0 {
		return false
	}
	scheme := strings.ToLower(string(uri[:colon]))
	for i, c := range scheme {
		if !(c >= 'a' && c <= 'z' || i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.')) {
			return false
		}
	}
	return slices.Contains(f.schemes, scheme)
}

// clampParams lowers every number in a CSI sequence to at most MaxStrictParam, and writes a number with leading
// zeros past five digits without them, so the sequence means the same with bounded numbers. seq is a complete
// sequence without the controls a terminal executes inside it.
func clampParams(seq []byte) []byte {
	if len(seq) < 3 {
		return seq
	}
	body := seq[2 : len(seq)-1]
	var out []byte
	done := 0 // body up to here is in out
	for i := 0; i < len(body); {
		if body[i] < '0' || body[i] > '9' {
			i++
			continue
		}
		j := i
		for j < len(body) && body[j] >= '0' && body[j] <= '9' {
			j++
		}
		if j-i > 5 || j-i == 5 && string(body[i:j]) > "10000" {
			if out == nil {
				out = append(make([]byte, 0, len(seq)), seq[:2]...)
			}
			v, _ := paramValue(body[i:j])
			out = append(out, body[done:i]...)
			out = strconv.AppendUint(out, uint64(min(v, MaxStrictParam)), 10)
			done = j
		}
		i = j
	}
	if out == nil {
		return seq
	}
	out = append(out, body[done:]...)
	return append(out, seq[len(seq)-1])
}

// isTitleOrLink reports whether an OSC body sets a window title (0, 1, 2) or a hyperlink (8).
func isTitleOrLink(body []byte) bool {
	semi := bytes.IndexByte(body, ';')
	if semi < 0 {
		return false
	}
	n, ok := paramValue(body[:semi])
	return ok && (n == 0 || n == 1 || n == 2 || n == 8)
}

// isClipboardOSC reports whether a raw OSC is an OSC 52 or OSC 5522 clipboard operation, ignoring the controls
// and leading zeros a terminal ignores in its number.
func isClipboardOSC(seq []byte, complete bool) bool {
	k := introIndex(seq)
	if k >= len(seq) || seq[k] != ']' {
		return false
	}
	body := seq[k+1:]
	if complete {
		if bytes.HasSuffix(body, []byte("\x1b\\")) {
			body = body[:len(body)-2]
		} else if bytes.HasSuffix(body, []byte{0x07}) {
			body = body[:len(body)-1]
		}
	}
	var value uint32
	semi, sub := false, false
	var rest []byte
	for i, c := range body {
		if c < 0x20 || c == 0x7f {
			continue
		}
		if c == ';' {
			semi = true
			rest = ignoredRemoved(body[i+1:])
			break
		}
		if c == ':' {
			sub = true
			continue
		}
		if sub {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
		value = satMulAdd(value, c-'0')
	}
	if !complete && !semi {
		return true
	}
	if value == 1337 {
		return hasPrefixFold(rest, "Copy=", !complete)
	}
	return value == 52 || value == 5522
}

// hasPrefixFold reports whether s starts with prefix, ignoring case; with partial, also whether s, cut off, could
// still turn into it.
func hasPrefixFold(s []byte, prefix string, partial bool) bool {
	if len(s) < len(prefix) {
		return partial && strings.EqualFold(string(s), prefix[:len(s)])
	}
	return strings.EqualFold(string(s[:len(prefix)]), prefix)
}

// iterm2Queries are OSC 1337 requests that make a terminal reply.
var iterm2Queries = []string{"ReportCellSize", "RequestUpload", "ReportVariable"}

// iterm2Removed reports an OSC 1337 request that is removed: one that makes the terminal reply, or with clipboard a
// clipboard write (Copy=).
func iterm2Removed(rest []byte, clipboard, partial bool) bool {
	for _, q := range iterm2Queries {
		if hasPrefixFold(rest, q, partial) {
			return true
		}
	}
	return clipboard && hasPrefixFold(rest, "Copy=", partial)
}

func satMulAdd(v uint32, d byte) uint32 {
	if v > (1<<32-1-uint32(d))/10 {
		return 1<<32 - 1
	}
	return v*10 + uint32(d)
}

// paramValue returns a parameter's value as a terminal reads it: leading zeros and sub-parameters do not count, and
// empty means 0. false when it is not a number.
func paramValue(param []byte) (uint32, bool) {
	if i := bytes.IndexByte(param, ':'); i >= 0 {
		param = param[:i]
	}
	var v uint32
	for _, c := range param {
		if c < '0' || c > '9' {
			return 0, false
		}
		v = satMulAdd(v, c-'0')
	}
	return v, true
}

func emitCSI(out *[]byte, seq []byte, strict bool) {
	if len(seq) < 3 {
		*out = append(*out, seq...)
		return
	}
	final := seq[len(seq)-1]
	body := seq[2 : len(seq)-1]
	var prefix byte
	if len(body) > 0 && body[0] >= '<' && body[0] <= '?' {
		prefix = body[0]
		body = body[1:]
	}
	split := len(body)
	for split > 0 && body[split-1] >= 0x20 && body[split-1] <= 0x2f {
		split--
	}
	params, inter := body[:split], string(body[split:])
	plain := inter == ""
	if prefix == '?' && plain && strings.IndexByte("hlsr", final) >= 0 {
		emitModes(out, params, final, strict)
		return
	}
	firstParam := params
	if i := bytes.IndexByte(params, ';'); i >= 0 {
		firstParam = params[:i]
	}
	first, firstOK := paramValue(firstParam)
	is := func(v uint32) bool { return firstOK && first == v }
	var removed bool
	switch final {
	case 'c': // DA1, DA2, DA3
		removed = plain && (prefix == 0 || prefix == '>' || prefix == '=')
	case 'n': // DSR, including cursor position and color scheme
		removed = plain && (prefix == 0 || prefix == '?')
	case 'p', 'w': // DECRQM, DECRQPSR
		removed = inter == "$"
	case 'q': // XTVERSION
		removed = plain && prefix == '>'
	case 'u': // kitty keyboard flags query, DECRQTSR, DECRQUPSS
		removed = (plain && prefix == '?') || (prefix == 0 && (inter == "$" || inter == "&"))
	case 'y': // DECRQCRA
		removed = prefix == 0 && inter == "*"
	case 't': // window operations and reports; the title stack (22, 23) stays
		removed = plain && prefix == 0 && !is(22) && !is(23)
	case 'S', 'm': // XTSMGRAPHICS, XTQMODKEYS
		removed = plain && prefix == '?'
	case 'x': // DECREQTPARM
		removed = plain && prefix == 0 && (is(0) || is(1))
	case '|': // XTREPORTSGR, DECRQLP
		removed = prefix == 0 && (inter == "#" || inter == "'")
	case 'R': // XTREPORTCOLORS
		removed = prefix == 0 && inter == "#"
	case 'v': // DECRQDE
		removed = prefix == 0 && inter == "\""
	}
	if final == 'S' && prefix == 0 && inter == "#" { // XTTITLEPOS
		removed = true
	}
	if strict {
		switch {
		case final == 'u' && plain && (prefix == '>' || prefix == '<' || prefix == '='): // kitty keyboard flags
			removed = true
		case final == 'm' && plain && prefix == '>': // XTMODKEYS (modifyOtherKeys)
			removed = true
		case inter == "'" && (final == 'z' || final == '{'): // DECELR, DECSLE: locator reports
			removed = true
		case prefix == 0 && plain && (final == 'h' || final == 'l'):
			emitANSIModes(out, params, final)
			return
		}
	}
	if !removed {
		*out = append(*out, seq...)
	}
}

// emitANSIModes passes an ANSI mode set or reset without LNM (20), which makes Enter send CR LF.
func emitANSIModes(out *[]byte, params []byte, final byte) {
	emitKeptModes(out, "\x1b[", params, final, func(v uint32) bool { return v == 20 })
}

func emitModes(out *[]byte, params []byte, final byte, strict bool) {
	emitKeptModes(out, "\x1b[?", params, final, func(v uint32) bool {
		return slices.Contains(reportingModes, v) || strict && slices.Contains(inputModes, v)
	})
}

// emitKeptModes passes a mode list without the modes removed reports. A list of only removed modes is dropped; an
// empty one stays. A list with a field that is not a number is dropped whole: terminals ignore it, and removing a
// field before a stray private marker would make it a mode list they read.
func emitKeptModes(out *[]byte, intro string, params []byte, final byte, removed func(uint32) bool) {
	var kept [][]byte
	for _, mode := range bytes.Split(params, []byte{';'}) {
		v, ok := paramValue(mode)
		if !ok || len(bytes.Trim(mode, "0123456789:")) > 0 {
			return
		}
		if removed(v) {
			continue
		}
		kept = append(kept, mode)
	}
	if len(kept) == 0 && len(params) > 0 {
		return
	}
	*out = append(*out, intro...)
	*out = append(*out, bytes.Join(kept, []byte{';'})...)
	*out = append(*out, final)
}

func splitFields(body []byte) [][]byte { return bytes.Split(body, []byte{';'}) }

func hasQuestionField(body []byte) bool {
	for _, f := range splitFields(body) {
		if string(f) == "?" {
			return true
		}
	}
	return false
}

// isOSCQuery reports color, palette, font, pointer, clipboard, and cell-size queries, which put "?" where a value
// would go, and kitty's color and notification queries ("key=?"). Kitty clipboard (5522) and drag and drop (72)
// requests are always removed; OSC 52 writes too when clipboard is set.
func isOSCQuery(body []byte, clipboard bool) bool {
	numPart := body
	semi := bytes.IndexByte(body, ';')
	if semi >= 0 {
		numPart = body[:semi]
	}
	n, ok := paramValue(numPart)
	if !ok {
		return false
	}
	switch {
	case n == 4 || n == 5 || (n >= 10 && n <= 19) || n == 22 || n == 50:
		return hasQuestionField(body)
	case n == 52:
		return clipboard || hasQuestionField(body)
	case n == 21 || n == 99:
		return bytes.Contains(body, []byte("=?"))
	case n == 72 || n == 5522:
		return true
	case n == 1337:
		if semi < 0 {
			return false
		}
		return iterm2Removed(body[semi+1:], clipboard, false)
	}
	return false
}

// oscQueryPrefix judges an OSC cut off at MaxPending by what has arrived: a number that has not ended counts as a
// query, and so does a color or font request, whose values are never that long.
func oscQueryPrefix(body []byte, clipboard bool) bool {
	semi := bytes.IndexByte(body, ';')
	if semi < 0 {
		return true
	}
	n, ok := paramValue(body[:semi])
	if !ok {
		return false
	}
	switch {
	case n == 4 || n == 5 || (n >= 10 && n <= 19) || n == 21 || n == 22 || n == 50 || n == 72 || n == 99 || n == 5522:
		return true
	case n == 52:
		if clipboard {
			return true
		}
		rest := body[semi+1:]
		data := bytes.IndexByte(rest, ';')
		if data < 0 {
			return true
		}
		return len(rest) == data+1 || rest[data+1] == '?'
	case n == 1337:
		return iterm2Removed(body[semi+1:], clipboard, true)
	}
	return false
}

// NewWriter returns a writer that filters everything written through it before writing it to w. A Write reports the
// whole of p as written when the filtered bytes were.
func NewWriter(w io.Writer, o Options) io.Writer { return &writer{w: w, f: New(o)} }

type writer struct {
	w io.Writer
	f *Filter
}

func (w *writer) Write(p []byte) (int, error) {
	if out := w.f.Feed(p); len(out) > 0 {
		if _, err := w.w.Write(out); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
