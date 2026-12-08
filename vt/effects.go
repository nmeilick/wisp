package vt

import (
	"math"

	"github.com/nmeilick/wisp/vt/internal/engine"
)

// Effects are requests the running program makes that the terminal cannot
// satisfy alone. Pass a value implementing any of these interfaces as
// Options.Effects or to SetEffects; only the implemented ones are
// registered, and the terminal ignores the others as the engine does by
// default.
//
// Every effect runs synchronously inside the Write (or Reset, Resize, or
// paste) that triggered it, on the same goroutine. Byte slices and strings
// passed in are copies the handler may keep. A handler may read the
// terminal, but Write from inside a handler fails with ErrReentrant. A panic
// in a handler leaves the terminal unusable and is re-raised from the call
// that triggered it.

// PTYWriter receives the terminal's replies to the program, such as answers
// to device status and mode queries. Without it, queries go unanswered.
type PTYWriter interface{ WritePTY(p []byte) }

// Beller receives BEL (0x07).
type Beller interface{ Bell() }

// TitleChanger learns about title changes (OSC 0 and 2).
type TitleChanger interface{ TitleChanged(title string) }

// PWDChanger learns about working directory changes (OSC 7, 9, and 1337).
// The value is unparsed; for OSC 7 it is usually a file:// URI.
type PWDChanger interface{ PWDChanged(pwd string) }

// Enquirer answers ENQ (0x05); an empty answer sends nothing.
type Enquirer interface{ Enquiry() []byte }

// XTVersioner answers XTVERSION (CSI > q); an empty answer reports
// "libghostty".
type XTVersioner interface{ XTVersion() string }

// SizeReport is the geometry reported for size queries.
type SizeReport struct {
	Rows, Cols            uint16
	CellWidth, CellHeight uint32 // pixels
}

// SizeReporter answers XTWINOPS size queries (CSI 14/16/18/19 t) and in-band
// size reports (mode 2048). Returning false suppresses the report.
type SizeReporter interface{ ReportSize() (SizeReport, bool) }

// ColorSchemeReporter answers color scheme queries (CSI ? 996 n). Returning
// false ignores the query.
type ColorSchemeReporter interface{ ReportColorScheme() (ColorScheme, bool) }

// DeviceAttributes answers device attribute queries.
type DeviceAttributes struct {
	// ConformanceLevel and Features answer DA1 (CSI c), for example
	// DAConformanceVT220 and DAFeatureANSIColor. At most 64 features.
	ConformanceLevel uint16
	Features         []uint16
	// DeviceType, FirmwareVersion, and ROMCartridge answer DA2 (CSI > c).
	DeviceType, FirmwareVersion, ROMCartridge uint16
	// UnitID answers DA3 (CSI = c).
	UnitID uint32
}

// DeviceAttributesReporter answers DA1, DA2, and DA3. Returning false
// answers with the engine's defaults (a VT220 with ANSI color).
type DeviceAttributesReporter interface {
	ReportDeviceAttributes() (DeviceAttributes, bool)
}

// ClipboardContent is one MIME representation of clipboard data.
type ClipboardContent struct {
	MIME string
	Data []byte
}

// ClipboardWriteRequest asks to put data on a clipboard (OSC 52, OSC 1337
// Copy, or Kitty's OSC 5522). All contents are representations of one value
// and must be stored together; no contents means clear the clipboard.
type ClipboardWriteRequest struct {
	Location    ClipboardLocation
	Contents    []ClipboardContent
	Name        string // the writing program's name, if the protocol carries one
	Granted     bool   // a remembered grant covers this request: skip any prompt
	CanRemember bool   // the reply may set Remember
}

// ClipboardWriteReply answers a ClipboardWriteRequest.
type ClipboardWriteReply struct {
	Result   ClipboardWriteResult
	Remember bool // remember the grant for this program (on success, if CanRemember)
}

// ClipboardWriter handles clipboard writes. Ask the user for consent here if
// needed; the stream waits until the method returns.
type ClipboardWriter interface {
	ClipboardWrite(req ClipboardWriteRequest) ClipboardWriteReply
}

// ClipboardReadRequest asks for clipboard contents (OSC 52 "?" or Kitty's
// OSC 5522).
type ClipboardReadRequest struct {
	Location    ClipboardLocation
	MIMEs       []string // wanted types in order of preference
	List        bool     // the program also wants the available types
	Name        string
	Granted     bool
	CanRemember bool
}

// ClipboardReadReply answers a ClipboardReadRequest.
type ClipboardReadReply struct {
	Result    ClipboardReadResult
	Contents  []ClipboardContent // one per requested type the clipboard has
	Available []string           // all types on the clipboard, when List is set
	Remember  bool
}

// ClipboardReader handles clipboard reads. Answering lets the program read
// the user's clipboard, so mediate consent; the stream waits until the method
// returns. Implementing it also turns on Kitty paste events (mode 5522).
type ClipboardReader interface {
	ClipboardRead(req ClipboardReadRequest) ClipboardReadReply
}

// Notifier shows desktop notifications (OSC 9 and 777).
type Notifier interface{ DesktopNotification(title, body string) }

// ProgressReporter receives progress reports (OSC 9;4). Percent is 0 to 100,
// or -1 when omitted.
type ProgressReporter interface {
	ProgressReport(state ProgressState, percent int)
}

// ProgramStatus is a program status report (OSC 7501). Text fields are
// decoded but untrusted.
type ProgramStatus struct {
	State    ProgramStatusState
	Kind     ProgramStatusKind
	Progress int // 0 to 100, or -1
	ID       string
	App      string
	Title    string
	Message  string
}

// ProgramStatusReporter receives program status reports. Implementing it
// also makes the terminal answer the protocol's support query.
type ProgramStatusReporter interface{ ProgramStatus(s ProgramStatus) }

// SemanticPromptEvent is a shell integration event (OSC 133).
type SemanticPromptEvent struct {
	Kind        SemanticPromptKind
	PromptKind  PromptKind // for SemanticPromptStart
	HasExitCode bool       // for SemanticCommandEnd
	ExitCode    int32
	Command     string // the command line, for SemanticOutputStart, when sent
	Error       string // for SemanticCommandEnd, when sent
}

// SemanticPrompter receives shell integration events. The screen is already
// updated when it runs.
type SemanticPrompter interface{ SemanticPrompt(e SemanticPromptEvent) }

// RenderHolder learns when the program asks the terminal to stop updating
// the screen (synchronized output, mode 2026) and when it may update again.
// Calls come in pairs.
type RenderHolder interface{ RenderHold(held bool) }

// FullResetter learns about full resets the program performs (RIS, ESC c),
// after the terminal reset itself. Title and working directory callbacks are
// not called for the cleared values.
type FullResetter interface{ FullReset() }

// WindowResizer receives requests to resize the window's text area
// (CSI 8 ; rows ; cols t); zero keeps that dimension. The terminal itself is
// not resized.
type WindowResizer interface{ ResizeWindow(rows, cols uint16) }

// UnknownSequence is an APC or OSC sequence the engine does not implement.
type UnknownSequence struct {
	Kind       UnknownKind
	Content    []byte        // between introducer and terminator, possibly truncated
	Truncated  bool          // Content was cut at the limit (SetUnknownMaxBytes)
	Terminator OSCTerminator // for UnknownOSC; end a reply the same way
}

// UnknownSequenceHandler receives unsupported sequences. Registering it sets
// the kept size to 2048 bytes unless SetUnknownMaxBytes chose one.
type UnknownSequenceHandler interface{ UnknownSequence(seq UnknownSequence) }

const defaultUnknownMaxBytes = 2048

// SetEffects replaces the effect handler. Effects h does not implement are
// unregistered. Effects are not part of a snapshot: set them again on a
// restored terminal (Restore does this from its Options).
func (t *Terminal) SetEffects(h any) error {
	t.effects = h
	for _, e := range t.effectTable() {
		var idx int32
		if e.has(h) {
			var ok bool
			if idx, ok = t.fnIdx[e.opt]; !ok {
				err := t.in.Do(func(*engine.Module) error {
					idx = t.in.AddFunc(e.fn)
					return nil
				})
				if err != nil {
					return err
				}
				t.fnIdx[e.opt] = idx
			}
		} else if _, ok := t.fnIdx[e.opt]; !ok {
			continue // never registered
		}
		err := t.in.Do(func(m *engine.Module) error {
			return check("ghostty_terminal_set", m.Xghostty_terminal_set(t.h, e.opt, idx))
		})
		if err != nil {
			return err
		}
	}
	if _, ok := h.(UnknownSequenceHandler); ok && t.unknownMax == 0 {
		return t.SetUnknownMaxBytes(defaultUnknownMaxBytes)
	}
	return nil
}

// effect runs a handler inside the engine call that triggered it.
func (t *Terminal) effect(f func()) {
	_ = t.in.Do(func(*engine.Module) error {
		t.in.Callback(f)
		return nil
	})
}

// effectReply runs a handler and then answer, which calls back into the
// engine; a fault in answer is an engine trap, not a handler panic.
func (t *Terminal) effectReply(handler, answer func()) {
	_ = t.in.Do(func(*engine.Module) error {
		t.in.Callback(handler)
		answer()
		return nil
	})
}

// replyBytes copies b into the persistent reply buffer, which stays valid
// after the callback returns until the next callback that uses it.
func (t *Terminal) replyBytes(b []byte) (int32, error) {
	if len(b) > math.MaxInt32/2 {
		return 0, ErrTooLarge
	}
	if int32(len(b)) > t.replyCap {
		t.in.Free(t.reply, t.replyCap)
		t.reply, t.replyCap = 0, 0
		n := max(int32(len(b)), 256)
		p, err := t.in.Malloc(n)
		if err != nil {
			return 0, err
		}
		t.reply, t.replyCap = p, n
	}
	t.in.PutBytes(t.reply, b)
	return t.reply, nil
}

type effectEntry struct {
	opt int32
	has func(any) bool
	fn  any
}

func implements[I any](h any) bool { _, ok := h.(I); return ok }

// effectTable lists every effect with the function-table entry that adapts
// the engine's callback to the Go interface.
func (t *Terminal) effectTable() []effectEntry {
	in := t.in
	return []effectEntry{
		{terminalOptionWritePty, implements[PTYWriter], fnTerminalWritePty(func(_, _, p, n int32) {
			t.effect(func() { t.effects.(PTYWriter).WritePTY(in.Bytes(p, n)) })
		})},
		{terminalOptionBell, implements[Beller], fnTerminalBell(func(_, _ int32) {
			t.effect(func() { t.effects.(Beller).Bell() })
		})},
		{terminalOptionEnquiry, implements[Enquirer], fnTerminalEnquiry(func(ret, _, _ int32) {
			in.PutU32(ret+offStringPtr, 0)
			in.PutU32(ret+offStringLen, 0)
			t.effect(func() {
				b := t.effects.(Enquirer).Enquiry()
				if p, err := t.replyBytes(b); err == nil && len(b) > 0 {
					in.PutU32(ret+offStringPtr, uint32(p))
					in.PutU32(ret+offStringLen, uint32(len(b)))
				}
			})
		})},
		{terminalOptionXtversion, implements[XTVersioner], fnTerminalXtversion(func(ret, _, _ int32) {
			in.PutU32(ret+offStringPtr, 0)
			in.PutU32(ret+offStringLen, 0)
			t.effect(func() {
				s := t.effects.(XTVersioner).XTVersion()
				if p, err := t.replyBytes([]byte(s)); err == nil && s != "" {
					in.PutU32(ret+offStringPtr, uint32(p))
					in.PutU32(ret+offStringLen, uint32(len(s)))
				}
			})
		})},
		{terminalOptionTitleChanged, implements[TitleChanger], fnTerminalTitleChanged(func(_, _ int32) {
			t.effect(func() { t.effects.(TitleChanger).TitleChanged(t.Title()) })
		})},
		{terminalOptionPWDChanged, implements[PWDChanger], fnTerminalPwdChanged(func(_, _ int32) {
			t.effect(func() { t.effects.(PWDChanger).PWDChanged(t.PWD()) })
		})},
		{terminalOptionSize, implements[SizeReporter], fnTerminalSize(func(_, _, out int32) int32 {
			var ok bool
			t.effect(func() {
				var r SizeReport
				if r, ok = t.effects.(SizeReporter).ReportSize(); ok {
					in.PutU16(out+offSizeReportSizeRows, r.Rows)
					in.PutU16(out+offSizeReportSizeColumns, r.Cols)
					in.PutU32(out+offSizeReportSizeCellWidth, r.CellWidth)
					in.PutU32(out+offSizeReportSizeCellHeight, r.CellHeight)
				}
			})
			return boolInt(ok)
		})},
		{terminalOptionColorScheme, implements[ColorSchemeReporter], fnTerminalColorScheme(func(_, _, out int32) int32 {
			var ok bool
			t.effect(func() {
				var s ColorScheme
				if s, ok = t.effects.(ColorSchemeReporter).ReportColorScheme(); ok {
					in.PutI32(out, int32(s))
				}
			})
			return boolInt(ok)
		})},
		{terminalOptionDeviceAttributes, implements[DeviceAttributesReporter], fnTerminalDeviceAttributes(func(_, _, out int32) int32 {
			var ok bool
			t.effect(func() {
				var da DeviceAttributes
				if da, ok = t.effects.(DeviceAttributesReporter).ReportDeviceAttributes(); !ok {
					return
				}
				pr := out + offDeviceAttributesPrimary
				in.PutU16(pr+offDeviceAttributesPrimaryConformanceLevel, da.ConformanceLevel)
				n := min(len(da.Features), 64)
				for i, f := range da.Features[:n] {
					in.PutU16(pr+offDeviceAttributesPrimaryFeatures+int32(2*i), f)
				}
				in.PutU32(pr+offDeviceAttributesPrimaryNumFeatures, uint32(n))
				se := out + offDeviceAttributesSecondary
				in.PutU16(se+offDeviceAttributesSecondaryDeviceType, da.DeviceType)
				in.PutU16(se+offDeviceAttributesSecondaryFirmwareVersion, da.FirmwareVersion)
				in.PutU16(se+offDeviceAttributesSecondaryRomCartridge, da.ROMCartridge)
				in.PutU32(out+offDeviceAttributesTertiary+offDeviceAttributesTertiaryUnitID, da.UnitID)
			})
			return boolInt(ok)
		})},
		{terminalOptionClipboardWrite, implements[ClipboardWriter], fnTerminalClipboardWrite(t.clipboardWrite)},
		{terminalOptionClipboardRead, implements[ClipboardReader], fnTerminalClipboardRead(t.clipboardRead)},
		{terminalOptionDesktopNotification, implements[Notifier], fnTerminalDesktopNotification(func(_, _, n int32) {
			t.effect(func() {
				t.effects.(Notifier).DesktopNotification(
					in.GhosttyString(n+offTerminalDesktopNotificationTitle),
					in.GhosttyString(n+offTerminalDesktopNotificationBody))
			})
		})},
		{terminalOptionProgressReport, implements[ProgressReporter], fnTerminalProgressReport(func(_, _, r int32) {
			t.effect(func() {
				t.effects.(ProgressReporter).ProgressReport(
					ProgressState(in.I32(r+offTerminalProgressReportState)),
					int(int8(in.U8(r+offTerminalProgressReportProgress))))
			})
		})},
		{terminalOptionProgramStatus, implements[ProgramStatusReporter], fnTerminalProgramStatus(func(_, _, s int32) {
			t.effect(func() {
				t.effects.(ProgramStatusReporter).ProgramStatus(ProgramStatus{
					State:    ProgramStatusState(in.I32(s + offTerminalProgramStatusState)),
					Kind:     ProgramStatusKind(in.I32(s + offTerminalProgramStatusKind)),
					Progress: int(int8(in.U8(s + offTerminalProgramStatusProgress))),
					ID:       in.GhosttyString(s + offTerminalProgramStatusID),
					App:      in.GhosttyString(s + offTerminalProgramStatusApp),
					Title:    in.GhosttyString(s + offTerminalProgramStatusTitle),
					Message:  in.GhosttyString(s + offTerminalProgramStatusMessage),
				})
			})
		})},
		{terminalOptionSemanticPrompt, implements[SemanticPrompter], fnTerminalSemanticPrompt(func(_, _, e int32) {
			t.effect(func() {
				t.effects.(SemanticPrompter).SemanticPrompt(SemanticPromptEvent{
					Kind:        SemanticPromptKind(in.I32(e + offTerminalSemanticPromptKind)),
					PromptKind:  PromptKind(in.I32(e + offTerminalSemanticPromptPromptKind)),
					HasExitCode: in.Bool(e + offTerminalSemanticPromptHasExitCode),
					ExitCode:    in.I32(e + offTerminalSemanticPromptExitCode),
					Command:     in.GhosttyString(e + offTerminalSemanticPromptCommand),
					Error:       in.GhosttyString(e + offTerminalSemanticPromptError),
				})
			})
		})},
		{terminalOptionRenderHold, implements[RenderHolder], fnTerminalRenderHold(func(_, _, held int32) {
			t.effect(func() { t.effects.(RenderHolder).RenderHold(held&1 != 0) })
		})},
		{terminalOptionReset, implements[FullResetter], fnTerminalReset(func(_, _ int32) {
			t.effect(func() { t.effects.(FullResetter).FullReset() })
		})},
		{terminalOptionResizeWindow, implements[WindowResizer], fnTerminalResizeWindow(func(_, _, r int32) {
			if in.I32(r+offTerminalResizeWindowTag) != terminalResizeWindowTagGrid {
				return
			}
			g := r + offTerminalResizeWindowValue + offTerminalResizeWindowValueGrid
			t.effect(func() {
				t.effects.(WindowResizer).ResizeWindow(in.U16(g+offTerminalResizeWindowGridRows), in.U16(g+offTerminalResizeWindowGridColumns))
			})
		})},
		{terminalOptionUnknownSequence, implements[UnknownSequenceHandler], fnTerminalUnknownSequence(func(_, _, s int32) {
			kind := UnknownKind(in.I32(s + offTerminalUnknownSequenceTag))
			v := s + offTerminalUnknownSequenceValue
			var seq UnknownSequence
			switch kind {
			case UnknownAPC:
				a := v + offTerminalUnknownSequenceValueAPC
				seq = UnknownSequence{Kind: kind, Truncated: in.Bool(a + offTerminalUnknownStringSequenceTruncated),
					Content: in.GhosttyBytes(a + offTerminalUnknownStringSequenceContent)}
			case UnknownOSC:
				o := v + offTerminalUnknownSequenceValueOSC
				seq = UnknownSequence{Kind: kind, Truncated: in.Bool(o + offTerminalUnknownOscSequenceTruncated),
					Content:    in.GhosttyBytes(o + offTerminalUnknownOscSequenceContent),
					Terminator: OSCTerminator(in.I32(o + offTerminalUnknownOscSequenceTerminator))}
			default:
				return
			}
			t.effect(func() { t.effects.(UnknownSequenceHandler).UnknownSequence(seq) })
		})},
	}
}

func boolInt(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func (t *Terminal) readContents(p int32, n uint32) []ClipboardContent {
	if n == 0 {
		return nil
	}
	out := make([]ClipboardContent, n)
	for i := range out {
		c := p + int32(i)*szClipboardContent
		out[i] = ClipboardContent{
			MIME: t.in.GhosttyString(c + offClipboardContentMime),
			Data: t.in.GhosttyBytes(c + offClipboardContentData),
		}
	}
	return out
}

// writeContents copies contents into scratch memory as an array of
// GhosttyClipboardContent.
func (t *Terminal) writeContents(contents []ClipboardContent) (int32, error) {
	if len(contents) == 0 {
		return 0, nil
	}
	arr, err := t.in.AllocN(len(contents), szClipboardContent)
	if err != nil {
		return 0, err
	}
	for i, c := range contents {
		e := arr + int32(i)*szClipboardContent
		if err := t.in.PutGhosttyString(e+offClipboardContentMime, c.MIME); err != nil {
			return 0, err
		}
		if err := t.in.PutGhosttyString(e+offClipboardContentData, string(c.Data)); err != nil {
			return 0, err
		}
	}
	return arr, nil
}

func (t *Terminal) writeStrings(ss []string) (int32, error) {
	if len(ss) == 0 {
		return 0, nil
	}
	arr, err := t.in.AllocN(len(ss), szString)
	if err != nil {
		return 0, err
	}
	for i, s := range ss {
		if err := t.in.PutGhosttyString(arr+int32(i)*szString, s); err != nil {
			return 0, err
		}
	}
	return arr, nil
}

func (t *Terminal) clipboardWrite(_, _, req int32) {
	in := t.in
	r := ClipboardWriteRequest{
		Location:    ClipboardLocation(in.I32(req + offClipboardWriteLocation)),
		Contents:    t.readContents(int32(in.U32(req+offClipboardWriteContents)), in.U32(req+offClipboardWriteContentsLen)),
		Name:        in.GhosttyString(req + offClipboardWriteName),
		Granted:     in.Bool(req + offClipboardWriteGranted),
		CanRemember: in.Bool(req + offClipboardWriteCanRemember),
	}
	var reply ClipboardWriteReply
	t.effectReply(func() { reply = t.effects.(ClipboardWriter).ClipboardWrite(r) }, func() {
		fn, ok := in.Func(int32(in.U32(req + offClipboardWriteReply))).(fnClipboardWriteReply)
		if !ok {
			return
		}
		p, err := in.Alloc(szClipboardWriteReply)
		if err != nil {
			return
		}
		in.PutU32(p+offClipboardWriteReplySize, szClipboardWriteReply)
		in.PutI32(p+offClipboardWriteReplyResult, int32(reply.Result))
		in.PutBool(p+offClipboardWriteReplyRemember, reply.Remember)
		fn(req, p)
	})
}

func (t *Terminal) clipboardRead(_, _, req int32) {
	in := t.in
	r := ClipboardReadRequest{
		Location:    ClipboardLocation(in.I32(req + offClipboardReadLocation)),
		List:        in.Bool(req + offClipboardReadList),
		Name:        in.GhosttyString(req + offClipboardReadName),
		Granted:     in.Bool(req + offClipboardReadGranted),
		CanRemember: in.Bool(req + offClipboardReadCanRemember),
	}
	mimes, n := int32(in.U32(req+offClipboardReadMimes)), int32(in.U32(req+offClipboardReadMimesLen))
	for i := range n {
		r.MIMEs = append(r.MIMEs, in.GhosttyString(mimes+i*szString))
	}
	var reply ClipboardReadReply
	t.effectReply(func() { reply = t.effects.(ClipboardReader).ClipboardRead(r) }, func() {
		fn, ok := in.Func(int32(in.U32(req + offClipboardReadReply))).(fnClipboardReadReply)
		if !ok {
			return
		}
		p, err := in.Alloc(szClipboardReadReply)
		if err != nil {
			return
		}
		contents, err := t.writeContents(reply.Contents)
		if err != nil {
			return
		}
		avail, err := t.writeStrings(reply.Available)
		if err != nil {
			return
		}
		in.PutU32(p+offClipboardReadReplySize, szClipboardReadReply)
		in.PutI32(p+offClipboardReadReplyResult, int32(reply.Result))
		in.PutU32(p+offClipboardReadReplyContents, uint32(contents))
		in.PutU32(p+offClipboardReadReplyContentsLen, uint32(len(reply.Contents)))
		in.PutU32(p+offClipboardReadReplyAvailable, uint32(avail))
		in.PutU32(p+offClipboardReadReplyAvailableLen, uint32(len(reply.Available)))
		in.PutBool(p+offClipboardReadReplyRemember, reply.Remember)
		fn(req, p)
	})
}
