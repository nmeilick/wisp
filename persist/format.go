package persist

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/nmeilick/wisp/api"
)

// File format: the magic "WSPE", a version byte, then a gzip stream (whose CRC catches damage) of the metadata's
// length as a uvarint, the metadata as JSON, and the redraw bytes. A reader skips files of another version; within a
// version, newer writers may add JSON members, which older readers ignore.
const (
	magic       = "WSPE"
	fileVersion = 1
	suffix      = ".ended"
	tempPrefix  = ".tmp-"

	// maxRecord bounds the uncompressed size of one file, so a damaged or hostile file cannot exhaust memory.
	maxRecord = 256 << 20
	// maxMeta bounds the metadata within it.
	maxMeta = 16 << 20
)

var (
	errFormat  = errors.New("not a saved session")
	errVersion = errors.New("saved by another format version")
)

// meta is what a file keeps besides the redraw: the final session object, the command records and alerts the
// terminal held, and the picture the redraw recreates.
type meta struct {
	Saved    time.Time       `json:"saved"`
	Info     api.SessionInfo `json:"info"`
	Commands []api.Command   `json:"commands,omitempty"`
	Alerts   []api.Alert     `json:"alerts,omitempty"`

	// Cols, Rows, AltScreen, Seq, and Offset describe the terminal the redraw recreates; History is the number of
	// scrollback rows it starts with.
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
	AltScreen bool   `json:"alt_screen,omitempty"`
	Seq       uint64 `json:"seq"`
	Offset    uint64 `json:"offset"`
	History   int    `json:"history,omitempty"`
}

// record is one saved session.
type record struct {
	meta
	Redraw []byte
}

// encode returns the file contents of r.
func encode(r *record) ([]byte, error) {
	m, err := json.Marshal(&r.meta)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.WriteString(magic)
	b.WriteByte(fileVersion)
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(binary.AppendUvarint(nil, uint64(len(m))))
	_, _ = zw.Write(m)
	_, _ = zw.Write(r.Redraw)
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// decode parses file contents.
func decode(data []byte) (*record, error) {
	if len(data) < len(magic)+1 || string(data[:len(magic)]) != magic {
		return nil, errFormat
	}
	if v := data[len(magic)]; v != fileVersion {
		return nil, fmt.Errorf("%w (version %d, this one reads %d)", errVersion, v, fileVersion)
	}
	zr, err := gzip.NewReader(bytes.NewReader(data[len(magic)+1:]))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errFormat, err)
	}
	body, err := io.ReadAll(io.LimitReader(zr, maxRecord+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errFormat, err)
	}
	if len(body) > maxRecord {
		return nil, fmt.Errorf("%w: larger than %d bytes uncompressed", errFormat, maxRecord)
	}
	n, k := binary.Uvarint(body)
	if k <= 0 || n > maxMeta || n > uint64(len(body)-k) {
		return nil, fmt.Errorf("%w: bad metadata length", errFormat)
	}
	r := &record{}
	if err := json.Unmarshal(body[k:k+int(n)], &r.meta); err != nil {
		return nil, fmt.Errorf("%w: metadata: %v", errFormat, err)
	}
	r.Redraw = body[k+int(n):]
	if err := r.check(); err != nil {
		return nil, fmt.Errorf("%w: %v", errFormat, err)
	}
	return r, nil
}

// check validates what restoring relies on.
func (r *record) check() error {
	in := &r.Info
	switch {
	case !in.ID.Valid(api.KindSession):
		return fmt.Errorf("bad session id %q", in.ID)
	case in.Process == nil || (in.Process.State != api.StateEnded && in.Process.State != api.StateLost):
		return errors.New("the session had not ended")
	case r.Cols < 1 || r.Rows < 1 || r.Cols > api.MaxCols || r.Rows > api.MaxRows:
		return fmt.Errorf("bad size %dx%d", r.Cols, r.Rows)
	case r.History < 0:
		return errors.New("negative history")
	}
	return nil
}
