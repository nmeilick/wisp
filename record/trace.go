package record

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// TraceVersion is the trace format version NewTrace writes.
const TraceVersion = 1

// Trace event names (the "ev" member of each line).
const (
	evStart  = "start"
	evOutput = "o"
	evRedraw = "redraw"
	evReset  = "reset"
	evInput  = "i"
	evResize = "r"
	evMode   = "mode"
	evMark   = "m"
	evCmd    = "cmd"
	evStop   = "stop"
)

// TraceHeader is the first line of a trace.
type TraceHeader struct {
	Cols, Rows int
	// Started is when the recording started; event times are offsets from it.
	Started time.Time
	// Name is the session's name.
	Name string
}

// Secret stands for input left out of a recording: a line that looked like a secret in the drop mode, with the
// prompt it answered, or a secret batch step, which a session feeds.
type Secret struct {
	Time   time.Time
	Prompt string
}

// Marks of a typed line (TypedLine.Mark).
const (
	// MarkSecret is a line that looks like a secret: typed while the terminal hid input, or typed without echo at a
	// password-like prompt.
	MarkSecret = api.MarkSecret
	// MarkUnechoed is a line that ended without the program echoing it, but at no password-like prompt.
	MarkUnechoed = api.MarkUnechoed
)

// TypedLine is a typed line the recorder marked (Mark): a suspected secret with the prompt it answered, or a line
// the program did not echo. A sealed secret carries the HPKE message in Sealed and no Data.
type TypedLine struct {
	Time   time.Time
	Data   []byte
	Mark   string
	Prompt string
	Sealed []byte
}

// FrameType returns api.TypeInput.
func (TypedLine) FrameType() string { return api.TypeInput }

// FrameType returns api.TypeInput.
func (Secret) FrameType() string { return api.TypeInput }

// Stopped is a trace's last event: why the recording ended and, when the program ended, how.
type Stopped struct {
	Reason api.RecordReason
	Exit   *api.Exit
}

// FrameType returns "stop".
func (Stopped) FrameType() string { return evStop }

// traceLine is one line of a trace, for writing and reading.
type traceLine struct {
	T         stamp            `json:"t"`
	Ev        string           `json:"ev"`
	Version   int              `json:"version,omitzero"`
	Cols      int              `json:"cols,omitzero"`
	Rows      int              `json:"rows,omitzero"`
	Started   time.Time        `json:"started,omitzero"`
	Name      string           `json:"name,omitzero"`
	AltScreen bool             `json:"alt_screen,omitzero"`
	Data      string           `json:"data,omitzero"`
	B64       []byte           `json:"b64,omitzero"`
	Secret    bool             `json:"secret,omitzero"`
	Mark      string           `json:"mark,omitzero"`
	Prompt    string           `json:"prompt,omitzero"`
	Sealed    []byte           `json:"sealed,omitzero"`
	Mode      *api.Mode        `json:"mode,omitzero"`
	Label     string           `json:"label,omitzero"`
	Source    api.MarkSource   `json:"source,omitzero"`
	Off       uint64           `json:"off,omitzero"`
	Phase     api.CommandPhase `json:"phase,omitzero"`
	N         uint64           `json:"n,omitzero"`
	Line      string           `json:"line,omitzero"`
	Exit      *int             `json:"exit,omitzero"`
	Reason    api.RecordReason `json:"reason,omitzero"`
	Code      *int             `json:"code,omitzero"`
	Signal    string           `json:"signal,omitzero"`
	EndedBy   api.EndedBy      `json:"ended_by,omitzero"`
}

// stamp is a time offset written as seconds with nine decimals, so a trace keeps exact nanoseconds.
type stamp time.Duration

// MarshalJSON writes seconds with nine decimals.
func (s stamp) MarshalJSON() ([]byte, error) {
	d := max(time.Duration(s), 0)
	b := strconv.AppendInt(nil, int64(d/time.Second), 10)
	b = append(b, '.')
	frac := strconv.AppendInt(nil, int64(d%time.Second), 10)
	for range 9 - len(frac) {
		b = append(b, '0')
	}
	return append(b, frac...), nil
}

// UnmarshalJSON parses a JSON number of seconds exactly, without going through a float when it can.
func (s *stamp) UnmarshalJSON(b []byte) error {
	text := string(b)
	if strings.ContainsAny(text, "eE") {
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || !(f >= 0 && f <= maxSeconds) {
			return fmt.Errorf("time %s out of range", text)
		}
		*s = stamp(f * float64(time.Second))
		return nil
	}
	whole, frac, _ := strings.Cut(text, ".")
	sec, err := strconv.ParseUint(whole, 10, 64)
	if err != nil || sec > maxSeconds {
		return fmt.Errorf("time %s out of range", text)
	}
	if len(frac) > 9 {
		frac = frac[:9]
	}
	var ns uint64
	if frac != "" {
		if ns, err = strconv.ParseUint(frac, 10, 64); err != nil {
			return fmt.Errorf("time %s: %w", text, err)
		}
		for range 9 - len(frac) {
			ns *= 10
		}
	}
	*s = stamp(time.Duration(sec)*time.Second + time.Duration(ns))
	return nil
}

// Trace writes wisp's trace format: one JSON object per line, with everything a live recording stream carries, in
// order and with exact timing (package documentation). Trace is not safe for concurrent use.
type Trace struct {
	w io.Writer
	n int64
}

// NewTrace writes h as the start line and returns a writer for the events.
func NewTrace(w io.Writer, h TraceHeader) (*Trace, error) {
	if h.Cols < 1 || h.Rows < 1 {
		return nil, fmt.Errorf("record: trace size %dx%d", h.Cols, h.Rows)
	}
	t := &Trace{w: w}
	err := t.line(traceLine{Ev: evStart, Version: TraceVersion, Cols: h.Cols, Rows: h.Rows, Started: h.Started.UTC(), Name: h.Name})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// Bytes returns the number of bytes written so far, the start line included.
func (t *Trace) Bytes() int64 { return t.n }

// Frame writes one frame at offset at: [api.Output], [api.Redraw], [api.Reset], [api.Input], [Secret], [TypedLine],
// [api.Resized], [api.Mode], [api.Marked], or [api.CommandMark]. Other frames are skipped.
func (t *Trace) Frame(at time.Duration, f api.Frame) error {
	l := traceLine{T: stamp(at)}
	switch f := f.(type) {
	case api.Output:
		l.Ev = evOutput
		setBytes(&l, f.Data)
	case api.Redraw:
		l.Ev = evRedraw
		setBytes(&l, f.Data)
	case api.Reset:
		l.Ev, l.Cols, l.Rows, l.AltScreen = evReset, f.Cols, f.Rows, f.AltScreen
	case api.Input:
		l.Ev = evInput
		setBytes(&l, f.Data)
	case Secret:
		l.Ev, l.Secret, l.Prompt = evInput, true, f.Prompt
	case TypedLine:
		l.Ev, l.Mark, l.Prompt, l.Sealed = evInput, f.Mark, f.Prompt, f.Sealed
		if f.Sealed == nil {
			setBytes(&l, f.Data)
		}
	case api.Resized:
		l.Ev, l.Cols, l.Rows = evResize, f.Cols, f.Rows
	case api.Mode:
		l.Ev, l.Mode = evMode, &f
	case api.Marked:
		l.Ev, l.Label, l.Source, l.Off = evMark, f.Label, f.Source, f.Offset
	case api.CommandMark:
		l.Ev, l.Phase, l.N, l.Line, l.Exit, l.Off = evCmd, f.Phase, f.N, f.Line, f.Exit, f.Offset
	default:
		return nil
	}
	if (l.Ev == evOutput || l.Ev == evRedraw || l.Ev == evInput) && !l.Secret && l.Data == "" && l.B64 == nil && l.Sealed == nil {
		return nil
	}
	return t.line(l)
}

// Stop writes the last line: why the recording ended and, when given, how the program ended.
func (t *Trace) Stop(at time.Duration, reason api.RecordReason, exit *api.Exit) error {
	l := traceLine{T: stamp(at), Ev: evStop, Reason: reason}
	if exit != nil {
		l.Code, l.Signal, l.EndedBy = exit.Code, exit.Signal, exit.EndedBy
	}
	return t.line(l)
}

// setBytes stores terminal bytes as text when they are valid UTF-8, else as base64, so a trace keeps them exactly.
func setBytes(l *traceLine, b []byte) {
	if utf8.Valid(b) {
		l.Data = string(b)
	} else {
		l.B64 = b
	}
}

func (t *Trace) line(l traceLine) error {
	// Labels, command lines, and names can hold invalid UTF-8; it becomes U+FFFD rather than failing the recording.
	b, err := json.Marshal(l, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return err
	}
	n, err := t.w.Write(append(b, '\n'))
	t.n += int64(n)
	return err
}

// TraceEvent is one decoded trace event. Frame is one of the types [Trace.Frame] accepts, or [Stopped]; times in
// the frames (Output.Time, Marked.At, ...) are absolute, the header's start plus At.
type TraceEvent struct {
	At    time.Duration
	Frame api.Frame
}

// TraceReader decodes a trace. Events of kinds it does not know are skipped, so newer traces stay readable.
type TraceReader struct {
	lr     lineReader
	header TraceHeader
}

// NewTraceReader reads and checks the start line.
func NewTraceReader(r io.Reader) (*TraceReader, error) {
	tr := &TraceReader{lr: lineReader{br: bufio.NewReader(r)}}
	line, _, err := tr.lr.next()
	if err == io.EOF {
		return nil, errors.New("record: empty trace")
	}
	if err != nil {
		return nil, err
	}
	var l traceLine
	if err := json.Unmarshal(line, &l, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, fmt.Errorf("record: trace start: %w", err)
	}
	if l.Ev != evStart || l.Version < 1 {
		return nil, errors.New("record: not a trace: the first line is no start event")
	}
	if l.Cols < 1 || l.Cols > api.MaxCols || l.Rows < 1 || l.Rows > api.MaxRows {
		return nil, fmt.Errorf("record: trace size %dx%d", l.Cols, l.Rows)
	}
	tr.header = TraceHeader{Cols: l.Cols, Rows: l.Rows, Started: l.Started, Name: l.Name}
	return tr, nil
}

// Header returns the trace's start line.
func (tr *TraceReader) Header() TraceHeader { return tr.header }

// Next returns the next event, or io.EOF after the last one.
func (tr *TraceReader) Next() (TraceEvent, error) {
	for {
		line, complete, err := tr.lr.next()
		if err != nil {
			return TraceEvent{}, err
		}
		if len(line) == 0 {
			continue
		}
		var l traceLine
		if err := json.Unmarshal(line, &l, jsontext.AllowInvalidUTF8(true)); err != nil {
			if !complete {
				return TraceEvent{}, ErrTruncated
			}
			return TraceEvent{}, fmt.Errorf("record: trace line %d: %w", tr.lr.num, err)
		}
		f, err := tr.frame(&l)
		if err != nil {
			return TraceEvent{}, fmt.Errorf("record: trace line %d: %w", tr.lr.num, err)
		}
		if f != nil {
			return TraceEvent{At: time.Duration(l.T), Frame: f}, nil
		}
	}
}

func (tr *TraceReader) frame(l *traceLine) (api.Frame, error) {
	at := tr.header.Started.Add(time.Duration(l.T))
	data := []byte(l.Data)
	if l.B64 != nil {
		data = l.B64
	}
	switch l.Ev {
	case evOutput:
		return api.Output{Data: data, Time: at}, nil
	case evRedraw:
		return api.Redraw{Data: data, Time: at}, nil
	case evInput:
		if l.Secret {
			return Secret{Time: at, Prompt: l.Prompt}, nil
		}
		if l.Mark != "" {
			return TypedLine{Time: at, Data: data, Mark: l.Mark, Prompt: l.Prompt, Sealed: l.Sealed}, nil
		}
		return api.Input{Data: data, Time: at}, nil
	case evReset, evResize:
		if l.Cols < 1 || l.Cols > api.MaxCols || l.Rows < 1 || l.Rows > api.MaxRows {
			return nil, fmt.Errorf("size %dx%d", l.Cols, l.Rows)
		}
		if l.Ev == evReset {
			return api.Reset{Cols: l.Cols, Rows: l.Rows, AltScreen: l.AltScreen}, nil
		}
		return api.Resized{Cols: l.Cols, Rows: l.Rows}, nil
	case evMode:
		if l.Mode == nil {
			return nil, errors.New("mode event without mode")
		}
		return *l.Mode, nil
	case evMark:
		return api.Marked{Label: l.Label, Offset: l.Off, At: at, Source: l.Source}, nil
	case evCmd:
		return api.CommandMark{Phase: l.Phase, N: l.N, Line: l.Line, Exit: l.Exit, Offset: l.Off, At: at}, nil
	case evStop:
		s := Stopped{Reason: l.Reason}
		if l.Code != nil || l.Signal != "" || l.EndedBy != "" {
			s.Exit = &api.Exit{Code: l.Code, Signal: l.Signal, EndedBy: l.EndedBy}
		}
		return s, nil
	}
	return nil, nil
}
