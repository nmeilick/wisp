package term

import (
	"bytes"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/vt"
)

// MarkOSC is the OSC number of the mark sequence: a program places a mark into the output timeline by printing
// ESC ] 7770 ; mark ; LABEL ST, where ST is ESC \ or BEL and LABEL is at most api.MaxLabelBytes of UTF-8 without
// control characters. Ghostty assigns no meaning to OSC 7770, so the engine hands the sequence on unchanged.
const MarkOSC = 7770

// effects receives the engine's callbacks. It runs inside engine calls: it may read the engine but never writes to
// it, and it queues events for the end of the call.
type effects struct{ t *Terminal }

func (f *effects) WritePTY(p []byte) { f.t.replies = append(f.t.replies, p...) }

func (f *effects) Bell() {
	t := f.t
	t.bells++
	t.sections.add(api.SectionAttention)
	t.emit(Bell{At: t.now()})
}

func (f *effects) TitleChanged(title string) {
	t := f.t
	title = cleanText(title, 1024)
	if title == t.title {
		return
	}
	t.title = title
	t.sections.add(api.SectionTerminal)
	t.emit(TitleChanged{Title: title})
}

func (f *effects) PWDChanged(pwd string) {
	t := f.t
	d := parseWorkDir(pwd)
	if t.dir != nil && *t.dir == d {
		return
	}
	t.dir = &d
	t.sections.add(api.SectionTerminal)
	t.emit(DirChanged{Dir: d})
}

func (f *effects) DesktopNotification(title, body string) {
	t := f.t
	n := api.Notification{Title: cleanText(title, 256), Text: cleanText(body, 4096), At: t.now()}
	t.notifications++
	t.notification = &n
	t.sections.add(api.SectionAttention)
	t.emit(Notified{Notification: n})
}

func (f *effects) ProgressReport(state vt.ProgressState, percent int) {
	names := map[vt.ProgressState]string{
		vt.ProgressRemove: "remove", vt.ProgressSet: "set", vt.ProgressError: "error",
		vt.ProgressIndeterminate: "indeterminate", vt.ProgressPause: "pause",
	}
	f.t.emit(Progress{State: names[state], Percent: percent})
}

// ClipboardWrite delivers OSC 52 writes only when the policy allows them; otherwise the program hears "denied".
func (f *effects) ClipboardWrite(req vt.ClipboardWriteRequest) vt.ClipboardWriteReply {
	t := f.t
	if t.opts.Clipboard != api.ClipboardAllow {
		return vt.ClipboardWriteReply{Result: vt.ClipboardWriteDenied}
	}
	loc := map[vt.ClipboardLocation]string{vt.ClipboardLocationStandard: "c", vt.ClipboardLocationSelection: "s",
		vt.ClipboardLocationPrimary: "p"}[req.Location]
	var data []byte
	for _, c := range req.Contents {
		if c.MIME == "" || strings.HasPrefix(c.MIME, "text/plain") {
			data = c.Data
			break
		}
	}
	if data == nil && len(req.Contents) > 0 {
		data = req.Contents[0].Data
	}
	t.emit(Clipboard{Location: loc, Data: bytes.Clone(data)})
	return vt.ClipboardWriteReply{Result: vt.ClipboardWriteSuccess}
}

func (f *effects) SemanticPrompt(e vt.SemanticPromptEvent) { f.t.semantic(e) }

func (f *effects) RenderHold(held bool) {
	t := f.t
	t.held = held
	if held {
		t.heldAt = t.now()
	}
}

func (f *effects) FullReset() {
	t := f.t
	t.marks.reset()
	t.bump = true
	t.sections.add(api.SectionShell)
}

func (f *effects) ReportSize() (vt.SizeReport, bool) {
	c, r := f.t.vt.Size()
	return vt.SizeReport{Cols: c, Rows: r}, true
}

func (f *effects) UnknownSequence(seq vt.UnknownSequence) {
	if seq.Kind != vt.UnknownOSC || seq.Truncated {
		return
	}
	rest, ok := bytes.CutPrefix(seq.Content, []byte("7770;mark;"))
	if !ok || len(rest) > api.MaxLabelBytes || !utf8.Valid(rest) || hasControl(rest) {
		return
	}
	t := f.t
	t.bump = true
	t.emit(Marked{Mark: api.Marked{Label: string(rest), At: t.now(), Source: api.MarkProgram}})
}

func hasControl(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// cleanText drops control characters and invalid UTF-8 and cuts s to at most max bytes at a character boundary.
func cleanText(s string, max int) string {
	var b strings.Builder
	for _, r := range s {
		if r == utf8.RuneError || r < 0x20 || (r >= 0x7f && r < 0xa0) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// parseWorkDir reads an OSC 7 value: a file:// URI, or a bare path some programs send.
func parseWorkDir(s string) api.WorkDir {
	if u, err := url.Parse(s); err == nil && u.Scheme == "file" {
		return api.WorkDir{Path: cleanText(u.Path, 4096), Host: cleanText(u.Host, 256)}
	}
	return api.WorkDir{Path: cleanText(s, 4096)}
}
