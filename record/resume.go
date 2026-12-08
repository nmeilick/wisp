package record

import (
	"io"
	"os"
	"slices"
	"time"

	"github.com/nmeilick/wisp/api"
)

// Suspended is a recorder's state for carrying it into another image of the process: the completed segments, the
// last recording, and the running recording, whose open file travels separately (Suspend returns it).
type Suspended struct {
	Segments []api.Segment `json:"segments,omitzero"`
	Last     api.Recording `json:"last,omitzero"`
	Active   *SuspendedRec `json:"active,omitzero"`
}

// SuspendedRec is a running recording's state. Durations are nanoseconds.
type SuspendedRec struct {
	Spec         api.RecordingSpec `json:"spec"`
	Name         string            `json:"name,omitzero"`
	AllowOutside bool              `json:"allow_outside,omitzero"`
	RotateEvery  int64             `json:"rotate_every_ns,omitzero"`
	Env          map[string]string `json:"env,omitzero"`
	Title        string            `json:"title,omitzero"`
	Command      string            `json:"command,omitzero"`
	Input        bool              `json:"input,omitzero"`
	Dir          string            `json:"dir"`
	First        string            `json:"first,omitzero"`
	Stem         string            `json:"stem,omitzero"`
	Ext          string            `json:"ext,omitzero"`
	Started      time.Time         `json:"started"`
	Cols         int               `json:"cols"`
	Rows         int               `json:"rows"`
	Hidden       bool              `json:"hidden,omitzero"`
	Mode         *api.Mode         `json:"mode,omitzero"`
	Seg          int               `json:"seg"`
	Path         string            `json:"path"`
	FileStart    time.Time         `json:"file_start"`
	Last         int64             `json:"last_ns"`
	Sealed       int64             `json:"sealed,omitzero"`
	NextRotate   int64             `json:"next_rotate,omitzero"`
	// Bytes is the size of the current file so far; Carry a character held back from the last output (casts), and
	// EncCols and EncRows the size the cast last recorded.
	Bytes   int64  `json:"bytes"`
	Carry   []byte `json:"carry,omitzero"`
	EncCols int    `json:"enc_cols,omitzero"`
	EncRows int    `json:"enc_rows,omitzero"`
	// RotateAt is when the next timed rotation is due.
	RotateAt time.Time `json:"rotate_at,omitzero"`
}

// Suspend stops the running recording's timers and returns the recorder's state with the recording's open file
// (nil when none runs), so the caller can hand both to the next image of the process. Nothing may feed or stop the
// recorder until Unsuspend or the exec. Unsuspend re-arms the timers when the exec did not happen.
func (r *Recorder) Suspend() (Suspended, *os.File) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := Suspended{Segments: slices.Clone(r.segments), Last: r.last}
	a := r.rec
	if a == nil {
		return st, nil
	}
	for _, t := range []Stopper{a.maxTimer, a.rotateTimer} {
		if t != nil {
			t.Stop()
		}
	}
	r.gen++ // a timer that already fired does nothing
	// A line waiting for its echo is decided now, so the next image starts with nothing held.
	for _, h := range r.takePending(a) {
		_ = a.enc.frame(a.offset(h.at), h.f)
	}
	sr := &SuspendedRec{Spec: a.spec, Name: a.opts.Name, AllowOutside: a.opts.AllowOutside,
		RotateEvery: int64(a.opts.RotateEvery), Env: a.opts.Env, Title: a.opts.Title, Command: a.opts.Command,
		Input: a.input, Dir: a.target.dir, First: a.target.first, Stem: a.target.stem, Ext: a.target.ext,
		Started: a.started, Cols: a.cols, Rows: a.rows, Hidden: a.hidden, Mode: a.mode, Seg: a.seg, Path: a.path,
		FileStart: a.fileStart, Last: int64(a.last), Sealed: a.sealed, NextRotate: a.nextRotate,
		Bytes: a.enc.bytes(), RotateAt: a.rotateAt}
	if c, ok := a.enc.(*castEnc); ok {
		sr.Carry, sr.EncCols, sr.EncRows = slices.Clone(c.c.carry), c.cols, c.rows
	}
	st.Active = sr
	return st, a.file
}

// Unsuspend re-arms the running recording's timers after a Suspend whose exec did not happen.
func (r *Recorder) Unsuspend() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a := r.rec; a != nil {
		r.armTimers(a, a.rotateAt)
	}
}

// armTimers starts a fresh generation's max and rotation timers for a, with the next rotation due at rotateAt.
func (r *Recorder) armTimers(a *active, rotateAt time.Time) {
	r.gen++
	gen := r.gen
	now := r.clock.Now()
	if a.spec.Max > 0 {
		a.maxTimer = r.clock.AfterFunc(max(a.started.Add(a.spec.Max.Std()).Sub(now), 0), func() { r.expire(gen) })
	}
	if a.opts.RotateEvery > 0 {
		if rotateAt.IsZero() {
			rotateAt = now.Add(a.opts.RotateEvery)
		}
		r.armRotateIn(a, gen, max(rotateAt.Sub(now), 0))
	}
}

// Resume continues a recording that a previous image of the process suspended, in a recorder that runs none. f is
// the recording's open file, positioned where the previous image stopped writing: the recording goes on in the same
// file without a gap or a repeat, and its times keep counting from the file's start. With st.Active nil, only the
// segments and the last recording are taken over.
//
// Resume owns f. When the recording cannot go on, Resume ends it with reason failed, as a write failure would: it
// writes the format's end after what the file holds, closes the file, records the segment (OnSegment) and the end
// (OnEnd), and returns why.
func (r *Recorder) Resume(st Suspended, f *os.File) error {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	if r.rec != nil {
		if f != nil {
			f.Close()
		}
		return api.Errorf(api.CodeBusy, "a recording already runs")
	}
	r.segments, r.last = slices.Clone(st.Segments), st.Last
	sr := st.Active
	if sr == nil {
		if f != nil {
			f.Close()
		}
		return nil
	}
	failed := func(err error) error {
		format := sr.Spec.Format
		if format == "" {
			format = api.RecordCast
		}
		r.endLost(f, sr.Path, format, sr.Input, sr.Started, sr.FileStart, &n)
		return err
	}
	if f == nil {
		return failed(api.Errorf(api.CodeInternal, "record: the recording's file was not handed over"))
	}
	if pos, err := f.Seek(0, io.SeekCurrent); err != nil || pos != sr.Bytes {
		return failed(api.Errorf(api.CodeInternal, "record: %s is at %d, want %d (%v)", sr.Path, pos, sr.Bytes, err))
	}
	a := &active{spec: sr.Spec, input: sr.Input, started: sr.Started, cols: sr.Cols, rows: sr.Rows, hidden: sr.Hidden,
		mode: sr.Mode, seg: sr.Seg, file: f, path: sr.Path, fileStart: sr.FileStart, last: time.Duration(sr.Last),
		sealed: sr.Sealed, nextRotate: sr.NextRotate,
		target: target{dir: sr.Dir, first: sr.First, stem: sr.Stem, ext: sr.Ext},
		opts: StartOptions{Cols: sr.Cols, Rows: sr.Rows, Name: sr.Name, AllowOutside: sr.AllowOutside,
			RotateEvery: time.Duration(sr.RotateEvery), Env: sr.Env, Title: sr.Title, Command: sr.Command}}
	if err := a.setupSecrets(); err != nil {
		r.endLost(f, sr.Path, sr.Spec.Format, sr.Input, sr.Started, sr.FileStart, &n)
		return err
	}
	switch sr.Spec.Format {
	case api.RecordTrace:
		a.enc = traceEnc{&Trace{w: f, n: sr.Bytes}}
	case api.RecordCast, "":
		a.enc = &castEnc{c: &Cast{w: f, n: sr.Bytes, carry: append(make([]byte, 0, 4), sr.Carry...)},
			cols: sr.EncCols, rows: sr.EncRows}
	default:
		err := api.Errorf(api.CodeInternal, "record: unknown format %q", sr.Spec.Format)
		r.endLost(f, sr.Path, "", sr.Input, sr.Started, sr.FileStart, &n)
		return err
	}
	r.rec = a
	r.armTimers(a, sr.RotateAt)
	r.log.Info("recording resumed", "path", a.path, "bytes", sr.Bytes)
	return nil
}

// Abandon ends a recording whose state a previous image of the process lost, from its open file alone: it reads the
// file's header for the format and the start, writes the format's end after what the file holds, and closes the
// file. The recording ends with reason failed, through OnSegment and OnEnd, so watchers learn that it ended. The
// file's name is taken as its path. Abandon owns f.
func (r *Recorder) Abandon(f *os.File) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	format, start := fileHeader(f)
	r.endLost(f, f.Name(), format, false, start, start, &n)
}

// fileHeader reads the format and the start time of a recording file from its first line. The format is empty when
// the file cannot be read or is neither a trace nor a cast.
func fileHeader(f *os.File) (api.RecordFormat, time.Time) {
	fi, err := f.Stat()
	if err != nil {
		return "", time.Time{}
	}
	if tr, err := NewTraceReader(io.NewSectionReader(f, 0, fi.Size())); err == nil {
		return api.RecordTrace, tr.Header().Started
	}
	if cr, err := NewCastReader(io.NewSectionReader(f, 0, fi.Size())); err == nil {
		return api.RecordCast, cr.Header().Timestamp
	}
	return "", time.Time{}
}

// endLost ends a recording that cannot go on in this image. With f handed over and the format known, it writes the
// format's end after what f holds; it closes f and records the failed segment, the last recording, and the
// unasked end.
func (r *Recorder) endLost(f *os.File, path string, format api.RecordFormat, input bool, started, fileStart time.Time, n *notes) {
	now := r.clock.Now()
	var size int64
	if f != nil {
		if format != "" {
			at := time.Duration(0)
			if !fileStart.IsZero() {
				at = max(now.Sub(fileStart), 0)
			}
			if err := finishLost(f, format, at); err != nil {
				r.log.Warn("ending a recording that cannot go on failed", "path", path, "err", err)
			}
		}
		if fi, err := f.Stat(); err == nil {
			size = fi.Size()
		}
		f.Close()
	}
	r.addSegment(api.Segment{Path: path, Bytes: size, Started: fileStart, Ended: now, Reason: api.RecordFailed}, n)
	r.last = api.Recording{Path: path, Format: format, Input: input, Started: started, Reason: api.RecordFailed}
	st := r.statusLocked()
	n.end = &st
	r.log.Warn("a recording could not go on and ended", "path", path)
}

// finishLost writes the format's end at the end of f, after a line break if the last line is not complete (when f
// can be read), and flushes f to disk. A cast has no end line.
func finishLost(f *os.File, format api.RecordFormat, at time.Duration) error {
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if end > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], end-1); err == nil && last[0] != '\n' {
			if _, err := f.Write([]byte{'\n'}); err != nil {
				return err
			}
		}
	}
	if format == api.RecordTrace {
		if err := (&Trace{w: f}).Stop(at, api.RecordFailed, nil); err != nil {
			return err
		}
	}
	return f.Sync()
}
