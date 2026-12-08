package record

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
)

// Asciicast v2 event codes.
const (
	CodeOutput = "o" // terminal output
	CodeInput  = "i" // typed input
	CodeResize = "r" // a size change, data "COLSxROWS"
	CodeMarker = "m" // a marker, data the label
)

// Marker labels of typed lines in a cast. A suspected secret gets "secret: PROMPT" right before its "i" event; a
// sealed one gets "secret sealed: PROMPT BASE64" (standard base64 of the HPKE message, the last word) and no "i"
// event; a line without echo gets "unechoed" before its "i" event. A dropped secret, or a secret batch step, gets
// "secret input" (with ": PROMPT" when a prompt is known) instead of its input.
const (
	SecretLabel       = "secret input"
	SecretMarkPrefix  = "secret: "
	SealedMarkPrefix  = "secret sealed: "
	UnechoedMarkLabel = "unechoed"
)

// MarkLabel returns the cast marker label of a client or program mark: as given, unless it could pass for the mark
// of a typed line (it starts with "secret" or is "unechoed"), which gets "mark: " before it, so only a recorder writes
// those.
func MarkLabel(label string) string {
	if strings.HasPrefix(label, "secret") || label == UnechoedMarkLabel {
		return "mark: " + label
	}
	return label
}

// maxLine bounds one line of a recording a decoder accepts.
const maxLine = 16 << 20

// maxChunk bounds the output bytes in one event line, so lines stay small even for large reads.
const maxChunk = 32 << 10

// maxSeconds bounds event times a decoder accepts (about 31 years), so durations never overflow.
const maxSeconds = 1e9

// Header is the first line of an asciicast v2 recording.
type Header struct {
	Width, Height int
	// Timestamp is when the recording started; zero leaves it out.
	Timestamp time.Time
	// IdleTimeLimit asks players to shorten longer pauses to this; zero leaves it out.
	IdleTimeLimit time.Duration
	Command       string
	Title         string
	// Env holds environment variables such as TERM; written with sorted keys.
	Env map[string]string
}

// Cast writes an asciicast v2 recording, one JSON line per event. Times are offsets from the recording's start. A
// multi-byte character split across two output chunks is held back and written whole with the next chunk; Flush
// writes what is left at the end. Cast is not safe for concurrent use.
type Cast struct {
	w     io.Writer
	carry []byte
	buf   []byte
	n     int64
}

// NewCast writes h as the header line and returns a writer for the events.
func NewCast(w io.Writer, h Header) (*Cast, error) {
	if h.Width < 1 || h.Height < 1 {
		return nil, fmt.Errorf("record: cast size %dx%d", h.Width, h.Height)
	}
	c := &Cast{w: w, carry: make([]byte, 0, 4)}
	b := append(c.buf[:0], `{"version":2,"width":`...)
	b = strconv.AppendInt(b, int64(h.Width), 10)
	b = append(b, `,"height":`...)
	b = strconv.AppendInt(b, int64(h.Height), 10)
	if !h.Timestamp.IsZero() {
		b = append(b, `,"timestamp":`...)
		b = strconv.AppendInt(b, h.Timestamp.Unix(), 10)
	}
	if h.IdleTimeLimit > 0 {
		b = append(b, `,"idle_time_limit":`...)
		b = strconv.AppendFloat(b, h.IdleTimeLimit.Seconds(), 'f', -1, 64)
	}
	if h.Command != "" {
		b = append(b, `,"command":`...)
		b = appendJSONString(b, []byte(h.Command))
	}
	if h.Title != "" {
		b = append(b, `,"title":`...)
		b = appendJSONString(b, []byte(h.Title))
	}
	if len(h.Env) > 0 {
		b = append(b, `,"env":{`...)
		for i, k := range slices.Sorted(maps.Keys(h.Env)) {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendJSONString(b, []byte(k))
			b = append(b, ':')
			b = appendJSONString(b, []byte(h.Env[k]))
		}
		b = append(b, '}')
	}
	b = append(b, "}\n"...)
	c.buf = b
	if err := c.write(b); err != nil {
		return nil, err
	}
	return c, nil
}

// Bytes returns the number of bytes written so far, the header included.
func (c *Cast) Bytes() int64 { return c.n }

// Output writes terminal output as "o" events.
func (c *Cast) Output(t time.Duration, data []byte) error {
	for len(data) > 0 {
		n := min(len(data), maxChunk)
		if err := c.output(t, data[:n], false); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Flush writes a character held back from the last output chunk, as U+FFFD, since nothing will complete it.
func (c *Cast) Flush(t time.Duration) error {
	return c.output(t, nil, true)
}

func (c *Cast) output(t time.Duration, data []byte, final bool) error {
	text := data
	if len(c.carry) > 0 {
		text = append(append(make([]byte, 0, len(c.carry)+len(data)), c.carry...), data...)
		c.carry = c.carry[:0]
	}
	if !final {
		tail := incompleteUTF8Tail(text)
		c.carry = append(c.carry, text[len(text)-tail:]...)
		text = text[:len(text)-tail]
	}
	if len(text) == 0 {
		return nil
	}
	return c.event(t, CodeOutput, text)
}

// Input writes typed bytes as "i" events.
func (c *Cast) Input(t time.Duration, data []byte) error {
	for len(data) > 0 {
		n := min(len(data), maxChunk)
		if err := c.event(t, CodeInput, data[:n]); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Typed writes a dropped line ([Secret]) or a marked one ([TypedLine]) with its marker (package documentation);
// other frames are skipped.
func (c *Cast) Typed(t time.Duration, f api.Frame) error {
	switch v := f.(type) {
	case Secret:
		if v.Prompt != "" {
			return c.Marker(t, SecretLabel+": "+v.Prompt)
		}
		return c.Marker(t, SecretLabel)
	case TypedLine:
		switch {
		case v.Mark == MarkSecret && v.Sealed != nil:
			return c.Marker(t, SealedMarkPrefix+strings.TrimLeft(v.Prompt+" ", " ")+base64.StdEncoding.EncodeToString(v.Sealed))
		case v.Mark == MarkSecret:
			if err := c.Marker(t, SecretMarkPrefix+v.Prompt); err != nil {
				return err
			}
		default:
			if err := c.Marker(t, UnechoedMarkLabel); err != nil {
				return err
			}
		}
		return c.inputWhole(t, v.Data)
	}
	return nil
}

// FromWire returns the recording frame of a typed line a live recording stream sent: a [TypedLine], or a [Secret]
// for a dropped one.
func FromWire(l api.TypedLine) api.Frame {
	if l.Dropped {
		return Secret{Time: l.Time, Prompt: l.Prompt}
	}
	return TypedLine{Time: l.Time, Data: l.Data, Mark: l.Mark, Prompt: l.Prompt, Sealed: l.Sealed}
}

// inputWhole writes data as one "i" event however long, so a marker before it covers all of it.
func (c *Cast) inputWhole(t time.Duration, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return c.event(t, CodeInput, data)
}

// Resize writes an "r" event.
func (c *Cast) Resize(t time.Duration, cols, rows int) error {
	return c.event(t, CodeResize, []byte(strconv.Itoa(cols)+"x"+strconv.Itoa(rows)))
}

// Marker writes an "m" event.
func (c *Cast) Marker(t time.Duration, label string) error {
	return c.event(t, CodeMarker, []byte(label))
}

func (c *Cast) event(t time.Duration, code string, data []byte) error {
	b := append(c.buf[:0], '[')
	b = appendSeconds(b, t)
	b = append(b, `,"`...)
	b = append(b, code...)
	b = append(b, `",`...)
	b = appendJSONString(b, data)
	b = append(b, "]\n"...)
	c.buf = b
	return c.write(b)
}

func (c *Cast) write(b []byte) error {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return err
}

// CastEvent is one decoded asciicast v2 event.
type CastEvent struct {
	Time time.Duration
	// Code is "o", "i", "r", "m", or a code from a newer writer, which readers should skip.
	Code string
	Data string
}

// Size parses the data of a resize event.
func (e CastEvent) Size() (cols, rows int, ok bool) {
	return parseSize(e.Data)
}

func parseSize(s string) (cols, rows int, ok bool) {
	w, h, found := strings.Cut(s, "x")
	if !found {
		return 0, 0, false
	}
	cols, err1 := strconv.Atoi(w)
	rows, err2 := strconv.Atoi(h)
	if err1 != nil || err2 != nil || cols < 1 || cols > api.MaxCols || rows < 1 || rows > api.MaxRows {
		return 0, 0, false
	}
	return cols, rows, true
}

// ErrTruncated reports a last line that ends without a newline and does not parse: a recording whose writer stopped
// mid-line. Everything before it decoded.
var ErrTruncated = errors.New("record: recording ends in a truncated line")

// CastReader decodes an asciicast v2 recording.
type CastReader struct {
	lr     lineReader
	header Header
}

// NewCastReader reads and checks the header line.
func NewCastReader(r io.Reader) (*CastReader, error) {
	cr := &CastReader{lr: lineReader{br: bufio.NewReader(r)}}
	line, _, err := cr.lr.next()
	if err == io.EOF {
		return nil, errors.New("record: empty recording")
	}
	if err != nil {
		return nil, err
	}
	h, err := parseCastHeader(line)
	if err != nil {
		return nil, err
	}
	cr.header = h
	return cr, nil
}

// Header returns the recording's header.
func (cr *CastReader) Header() Header { return cr.header }

// Next returns the next event, or io.EOF after the last one. Blank lines are skipped.
func (cr *CastReader) Next() (CastEvent, error) {
	for {
		line, complete, err := cr.lr.next()
		if err != nil {
			return CastEvent{}, err
		}
		if len(line) == 0 {
			continue
		}
		ev, err := parseCastEvent(line)
		if err != nil {
			if !complete {
				return CastEvent{}, ErrTruncated
			}
			return CastEvent{}, fmt.Errorf("record: line %d: %w", cr.lr.num, err)
		}
		return ev, nil
	}
}

func parseCastHeader(line []byte) (Header, error) {
	var h struct {
		Version       int               `json:"version"`
		Width         int               `json:"width"`
		Height        int               `json:"height"`
		Timestamp     float64           `json:"timestamp"`
		IdleTimeLimit float64           `json:"idle_time_limit"`
		Command       string            `json:"command"`
		Title         string            `json:"title"`
		Env           map[string]string `json:"env"`
	}
	if err := json.Unmarshal(line, &h, jsontext.AllowInvalidUTF8(true)); err != nil {
		return Header{}, fmt.Errorf("record: cast header: %w", err)
	}
	if h.Version != 2 {
		return Header{}, fmt.Errorf("record: cast version %d, want 2", h.Version)
	}
	if h.Width < 1 || h.Width > api.MaxCols || h.Height < 1 || h.Height > api.MaxRows {
		return Header{}, fmt.Errorf("record: cast size %dx%d", h.Width, h.Height)
	}
	out := Header{Width: h.Width, Height: h.Height, Command: h.Command, Title: h.Title, Env: h.Env}
	if h.Timestamp > 0 && h.Timestamp < maxSeconds*10 {
		out.Timestamp = time.Unix(int64(h.Timestamp), 0)
	}
	if h.IdleTimeLimit > 0 && h.IdleTimeLimit < maxSeconds {
		out.IdleTimeLimit = time.Duration(h.IdleTimeLimit * float64(time.Second))
	}
	return out, nil
}

func parseCastEvent(line []byte) (CastEvent, error) {
	var parts []jsontext.Value
	if err := json.Unmarshal(line, &parts, jsontext.AllowInvalidUTF8(true)); err != nil {
		return CastEvent{}, err
	}
	if len(parts) < 3 {
		return CastEvent{}, errors.New("event needs time, code, and data")
	}
	var secs float64
	var ev CastEvent
	if err := json.Unmarshal(parts[0], &secs); err != nil {
		return CastEvent{}, fmt.Errorf("event time: %w", err)
	}
	if math.IsNaN(secs) || secs < 0 || secs > maxSeconds {
		return CastEvent{}, fmt.Errorf("event time %v out of range", secs)
	}
	if err := json.Unmarshal(parts[1], &ev.Code); err != nil {
		return CastEvent{}, fmt.Errorf("event code: %w", err)
	}
	if err := json.Unmarshal(parts[2], &ev.Data, jsontext.AllowInvalidUTF8(true)); err != nil {
		return CastEvent{}, fmt.Errorf("event data: %w", err)
	}
	ev.Time = time.Duration(math.Round(secs*1e6)) * time.Microsecond
	return ev, nil
}

// lineReader splits a recording into lines of at most maxLine bytes.
type lineReader struct {
	br  *bufio.Reader
	num int
	buf []byte
}

// next returns the next line without its line ending, and whether a newline ended it.
func (l *lineReader) next() (line []byte, complete bool, err error) {
	l.buf = l.buf[:0]
	for {
		chunk, err := l.br.ReadSlice('\n')
		l.buf = append(l.buf, chunk...)
		if len(l.buf) > maxLine {
			return nil, false, fmt.Errorf("record: line %d is longer than %d bytes", l.num+1, maxLine)
		}
		switch {
		case err == nil:
			l.num++
			return trimEOL(l.buf), true, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == io.EOF && len(l.buf) > 0:
			l.num++
			return trimEOL(l.buf), false, nil
		default:
			return nil, false, err
		}
	}
}

func trimEOL(b []byte) []byte {
	b = bytes.TrimSuffix(b, []byte("\n"))
	return bytes.TrimSuffix(b, []byte("\r"))
}
