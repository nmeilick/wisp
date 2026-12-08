package wisptest

import (
	"bytes"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/vtfilter"
)

// The fake follows the few parts of the output that clients see as state, as the server's terminal does: the DEC
// private modes behind mode frames (alternate screen, cursor keys, mouse reporting, focus events, bracketed paste)
// and the OSC 133 marks behind the shell's state and prompt_seq. Everything else in the output stays opaque.

// maxCarry bounds an escape sequence cut at the end of one output and kept for the next; a longer one is dropped.
const maxCarry = 4096

// follower is the output state the fake keeps between outputs.
type follower struct {
	carry     []byte
	mouse     [4]bool // x10 (9), normal (1000), button (1002), any (1003)
	secondary bool    // the latest OSC 133 prompt start was not a primary prompt
}

// followLocked reads output for mode changes and shell marks.
func (x *Session) followLocked(data []byte) {
	f := &x.follow
	buf := data
	if len(f.carry) > 0 {
		buf = append(f.carry, data...)
		f.carry = nil
	}
	for i := 0; i < len(buf); i++ {
		if buf[i] != 0x1b {
			continue
		}
		if i+1 >= len(buf) {
			x.keepLocked(buf[i:])
			return
		}
		switch buf[i+1] {
		case '[':
			j := i + 2
			for j < len(buf) && (buf[j] < 0x40 || buf[j] > 0x7e) {
				j++
			}
			if j >= len(buf) {
				x.keepLocked(buf[i:])
				return
			}
			if params := string(buf[i+2 : j]); strings.HasPrefix(params, "?") && (buf[j] == 'h' || buf[j] == 'l') {
				for _, p := range strings.Split(params[1:], ";") {
					if n, err := strconv.Atoi(p); err == nil {
						x.decsetLocked(n, buf[j] == 'h')
					}
				}
			}
			i = j
		case ']':
			end, next := oscEnd(buf, i+2)
			if end < 0 {
				x.keepLocked(buf[i:])
				return
			}
			if body := string(buf[i+2 : end]); strings.HasPrefix(body, "133;") {
				x.shellMarkLocked(body[4:])
			}
			i = next - 1
		}
	}
}

// keepLocked keeps a cut escape sequence for the next output.
func (x *Session) keepLocked(rest []byte) {
	if len(rest) <= maxCarry {
		x.follow.carry = bytes.Clone(rest)
	}
}

// oscEnd finds the terminator of an OSC string starting at i: the index where the string ends and the index after
// the terminator (BEL or ESC \), or -1 when the string is cut.
func oscEnd(b []byte, i int) (end, next int) {
	for ; i < len(b); i++ {
		switch {
		case b[i] == 0x07:
			return i, i + 1
		case b[i] == 0x1b && i+1 < len(b) && b[i+1] == '\\':
			return i, i + 2
		case b[i] == 0x1b && i+1 >= len(b):
			return -1, -1
		}
	}
	return -1, -1
}

// decsetLocked applies one DEC private mode set or reset.
func (x *Session) decsetLocked(n int, on bool) {
	t, f := x.info.Terminal, &x.follow
	switch n {
	case 1:
		t.Modes.CursorKeys = on
	case 47, 1047, 1049:
		t.AltScreen = on
	case 9:
		f.mouse[0] = on
	case 1000:
		f.mouse[1] = on
	case 1002:
		f.mouse[2] = on
	case 1003:
		f.mouse[3] = on
	case 1004:
		t.Modes.FocusEvents = on
	case 2004:
		t.Modes.BracketedPaste = on
	default:
		return
	}
	t.Modes.Mouse = ""
	for i, name := range []string{"x10", "normal", "button", "any"} {
		if f.mouse[i] {
			t.Modes.Mouse = name
		}
	}
}

// shellMarkLocked applies one OSC 133 mark: A a prompt starts, B the prompt waits for input, C a command's output
// starts, D the command ended.
func (x *Session) shellMarkLocked(mark string) {
	if mark == "" {
		return
	}
	sh := x.info.Shell
	switch mark[0] {
	case 'A':
		x.follow.secondary = strings.Contains(mark, "k=s") || strings.Contains(mark, "k=c")
		if !x.follow.secondary || sh.State == api.ShellRunning {
			sh.State = api.ShellUnknown
		}
	case 'B':
		if x.follow.secondary {
			sh.State = api.ShellUnknown
			return
		}
		sh.State = api.ShellPrompt
		sh.PromptSeq++
		x.promptInput = x.info.Activity.InputSeq
	case 'C':
		sh.State = api.ShellRunning
	case 'D':
		if sh.State == api.ShellRunning {
			sh.State = api.ShellUnknown
		}
	}
}

// modeLocked returns the modes a mode frame carries now.
func (x *Session) modeLocked() api.Mode {
	t := x.info.Terminal
	m := api.Mode{AltScreen: t.AltScreen, Modes: t.Modes}
	if t.HiddenInput != nil {
		h := *t.HiddenInput
		m.HiddenInput = &h
	}
	if x.info.Process.TTY != nil {
		tty := *x.info.Process.TTY
		m.TTY = &tty
	}
	return m
}

// noteModeLocked sends a mode frame to every attach stream when the modes changed since the last one.
func (x *Session) noteModeLocked() {
	m := x.modeLocked()
	if modeEqual(m, x.mode) {
		return
	}
	x.mode = m
	for _, c := range x.attachments() {
		c.q.push(m)
		c.feedLive(m)
	}
}

func modeEqual(a, b api.Mode) bool {
	return a.AltScreen == b.AltScreen && a.Modes == b.Modes &&
		(a.HiddenInput == nil) == (b.HiddenInput == nil) && (a.HiddenInput == nil || *a.HiddenInput == *b.HiddenInput) &&
		(a.TTY == nil) == (b.TTY == nil) && (a.TTY == nil || *a.TTY == *b.TTY)
}

// promptGuardLocked reports why a batch with Require.Prompt may not go in, as the server's prompt guard does.
func (x *Session) promptGuardLocked(seq uint64) error {
	sh, t := x.info.Shell, x.info.Terminal
	why := ""
	switch {
	case sh.State != api.ShellPrompt:
		why = "the shell does not wait at its prompt"
	case sh.PromptSeq != seq:
		why = "the prompt is not the one with that prompt_seq"
	case x.info.Activity.InputSeq != x.promptInput:
		why = "something was typed since the prompt appeared"
	case t.AltScreen:
		why = "the session is not on its normal screen"
	case !t.Modes.BracketedPaste:
		why = "the program has bracketed paste off"
	case t.HiddenInput != nil && *t.HiddenInput:
		why = "the session reads hidden input, as a password prompt does"
	}
	if why == "" {
		return nil
	}
	e := api.Errorf(api.CodeGuard, "%s", why)
	e.Guard = "prompt"
	return e
}

// stepBytes returns what a step writes: its text, or its paste prepared for the terminal's modes. The fake encodes
// no keys, mouse events, or focus reports.
func (x *Session) stepBytes(st api.Step) []byte {
	switch {
	case st.Text != "":
		return []byte(st.Text)
	case st.Paste != "":
		return pasteBytes(st.Paste, x.info.Terminal.Modes.BracketedPaste)
	}
	return nil
}

// pasteBytes prepares pasted text as the server does: CR LF and LF become CR, and with bracketed paste the text is
// wrapped in the paste markers, with any end marker inside it removed.
func pasteBytes(text string, bracketed bool) []byte {
	const start, end = "\x1b[200~", "\x1b[201~"
	var out []byte
	if bracketed {
		out = append(out, start...)
	}
	body := len(out)
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\r' && i+1 < len(text) && text[i+1] == '\n' {
			continue
		}
		if c == '\n' {
			c = '\r'
		}
		out = append(out, c)
		if bracketed && bytes.HasSuffix(out[body:], []byte(end)) {
			out = out[:len(out)-len(end)]
		}
	}
	if bracketed {
		out = append(out, end...)
	}
	return out
}

// inputLocked delivers typed bytes to the attach streams that asked for input (AttachOptions.Input): never a
// secret step, and typed lines as each stream's recording rules decide, or all as typed with Passwords.
func (x *Session) inputLocked(p []byte, secret bool) {
	if len(p) == 0 {
		return
	}
	now := x.svc.now()
	for _, c := range x.attachments() {
		switch {
		case c.live != nil && secret:
			c.feedLive(record.Secret{})
		case c.live != nil:
			c.feedLive(api.Input{Data: bytes.Clone(p), Time: now})
		case c.input && !secret:
			f := api.Input{Data: bytes.Clone(p)}
			if c.stamps {
				f.Time = now
			}
			c.q.push(f)
		}
	}
}

// openLive sets up the recording rules of an attach stream with AttachOptions.Input, as the server's live recording
// stream has them: the same filter decides which typed lines are suspected secrets. The service is locked.
func (m *memStream) openLive(o api.AttachOptions) error {
	m.input = o.Input
	m.typedFrames = o.WantsFrame(api.TypeTyped)
	spec := o.InputSpec()
	if !o.Input || spec.Passwords {
		return nil
	}
	s := m.svc
	live, err := record.NewFilter(spec, record.FilterConfig{
		Clock: fakeClock{s.now},
		Emit: func(f api.Frame) {
			m.liveMu.Lock()
			m.liveOut = append(m.liveOut, f)
			m.liveMu.Unlock()
		},
		Late: func() {
			s.mu.Lock()
			m.drainLive()
			s.mu.Unlock()
		},
	})
	if err != nil {
		return err
	}
	m.live = live
	return nil
}

// feedLive hands a frame to the stream's recording rules and queues what they decided.
func (m *memStream) feedLive(f api.Frame) {
	if m.live == nil {
		return
	}
	m.live.Feed(f)
	m.drainLive()
}

// drainLive queues what the stream's recording rules decided. A client that does not take typed frames gets
// unechoed lines as plain input and never a suspected secret. The service is locked.
func (m *memStream) drainLive() {
	m.liveMu.Lock()
	out := m.liveOut
	m.liveOut = nil
	m.liveMu.Unlock()
	stamp := func(t time.Time) time.Time {
		if m.stamps {
			return t
		}
		return time.Time{}
	}
	for _, f := range out {
		switch v := f.(type) {
		case api.Input:
			m.q.push(api.Input{Data: v.Data, Time: stamp(v.Time)})
		case record.TypedLine:
			switch {
			case m.typedFrames:
				m.q.push(api.TypedLine{Mark: v.Mark, Prompt: v.Prompt, Data: v.Data, Sealed: v.Sealed, Time: stamp(v.Time)})
			case v.Mark == record.MarkUnechoed:
				m.q.push(api.Input{Data: v.Data, Time: stamp(v.Time)})
			}
		case record.Secret:
			if m.typedFrames {
				m.q.push(api.TypedLine{Mark: api.MarkSecret, Prompt: v.Prompt, Dropped: true, Time: stamp(v.Time)})
			}
		}
	}
}

// fakeClock is the service's clock for the recording rules, with real timers.
type fakeClock struct{ now func() time.Time }

func (c fakeClock) Now() time.Time                                   { return c.now() }
func (fakeClock) After(d time.Duration) <-chan time.Time             { return time.After(d) }
func (fakeClock) AfterFunc(d time.Duration, f func()) record.Stopper { return time.AfterFunc(d, f) }

// displayTypeLocked returns the Type policy of the session's group, or "" outside a group.
func (x *Session) displayTypeLocked() string {
	if g := x.svc.groups[x.info.Group]; x.info.Group != "" && g != nil {
		return g.spec.Policy.Type
	}
	return ""
}

// displayWriterLocked refuses a group display the writer role, and its keys, when the group's policy lets displays
// type no keys, as the server does.
func (x *Session) displayWriterLocked() error {
	switch x.displayTypeLocked() {
	case "none":
		return api.Errorf(api.CodeRefused, "the group's policy forbids its displays to type")
	case "prompt":
		return api.Errorf(api.CodeRefused, "the group's policy lets its displays paste one line at a shell prompt, not type keys")
	}
	return nil
}

// displayInputLocked applies the group's Type policy to a batch a group display typed (Batch.Display): "none"
// refuses it, "prompt" accepts one pasted line at the shell's primary prompt, and "keys" only while the terminal
// echoes.
func (x *Session) displayInputLocked(b api.Batch) (api.Batch, error) {
	no := false
	switch x.displayTypeLocked() {
	case "none":
		return b, api.Errorf(api.CodeRefused, "the group's policy forbids its displays to type")
	case "prompt":
		sh := x.info.Shell
		if len(b.Steps) != 1 || b.Steps[0].Paste == "" || strings.ContainsAny(b.Steps[0].Paste, "\r\n") || sh == nil ||
			sh.State != api.ShellPrompt {
			return b, api.Errorf(api.CodeRefused, "the group's policy lets its displays paste one line at a shell prompt")
		}
		b.Require.Prompt, b.Require.HiddenInput = sh.PromptSeq, &no
	case "keys":
		b.Require.HiddenInput = &no
	}
	return b, nil
}

// hiddenGuardLocked checks Require.HiddenInput as the server does.
func (x *Session) hiddenGuardLocked(want *bool) error {
	if want == nil {
		return nil
	}
	h := x.info.Terminal.HiddenInput
	switch {
	case h == nil:
		return api.Errorf(api.CodeUnsupported, "this platform cannot tell whether input is hidden")
	case *h == *want:
		return nil
	case *h:
		e := api.Errorf(api.CodeGuard, "the terminal reads hidden input")
		e.Guard = "hidden_input"
		return e
	}
	e := api.Errorf(api.CodeGuard, "the terminal echoes input")
	e.Guard = "hidden_input"
	return e
}

// newFilter returns the output filter of an attach stream, as the server sets it up: queries removed on request,
// the strict profile on request, and clipboard operations unless the session's policy lets them through.
func (x *Session) newFilter(o api.AttachOptions) *vtfilter.Filter {
	return vtfilter.New(vtfilter.Options{Queries: o.FilterQueries, Strict: o.FilterStrict,
		Clipboard: !x.info.Policy.Clipboard})
}
