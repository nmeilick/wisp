package record

import (
	"bytes"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// DefaultMaxSegments is how many completed segments a Recorder lists when Config.MaxSegments is zero.
const DefaultMaxSegments = 64

// Config sets up a [Recorder].
type Config struct {
	// Dir is the recording directory: files of recordings without a path go there, and a recording's path must lie
	// inside it unless the caller allows otherwise (StartOptions.AllowOutside). Empty means the server keeps none, so
	// every recording needs a path the caller allows.
	Dir string
	// Base names numbered files in Dir: Base-N.cast. Empty means "record".
	Base string
	// Limits bound recording specs; the zero value means api.DefaultLimits().
	Limits api.Limits
	// MaxBytes ends a recording (reason limit, after a LimitMarkLabel mark) once all its segments together reach this
	// size; zero means no limit.
	MaxBytes int64
	// MaxSegments bounds the completed segments listed in api.Recording.Segments, oldest dropped first.
	MaxSegments int
	Logger      *slog.Logger
	// Clock defaults to the system clock.
	Clock Clock
	// Policy is the server's floor for recordings (api.RecordPolicy.Apply): Start fills in its mode, key, and input
	// and refuses specs below it.
	Policy api.RecordPolicy
	// onDecide, when set, runs after a timer decided a line, without the lock held (for a Filter).
	onDecide func()
	// CursorLine returns the text of the cursor's screen line; the recorder calls it, with its lock held, only from
	// Feed with an input frame (at a line's first key and its Enter), to see the prompt the line answers. The
	// recorder also follows the output's last line itself, and a prompt either shows counts.
	CursorLine func() string
	// OnSegment is called whenever a segment completes (rotation or end), for the session's recording event.
	OnSegment func(api.Segment)
	// OnEnd is called when a recording ends without a Stop call: its Max passed, MaxBytes was reached, writing
	// failed, or an exit frame arrived. It gets what Stop would have returned.
	//
	// Both run after the recorder's lock is released, so they may call the recorder. Calls caused by different
	// goroutines (a timer's rotation and a concurrent Feed, say) can therefore arrive out of order, and an OnEnd for
	// one recording can arrive after the next one started; Segment.Started and Recording.Started tell them apart.
	OnEnd func(api.Recording)
}

// StartOptions are the session's part of starting a recording.
type StartOptions struct {
	// Cols and Rows are the terminal size when the recording starts.
	Cols, Rows int
	// Name is the session's name, written into a trace's start line.
	Name string
	// AllowOutside lets the spec's path lie outside Config.Dir. The caller sets it only for clients that hold the
	// record.file action.
	AllowOutside bool
	// RotateEvery seals the file and starts the next segment at this interval; zero never rotates by time.
	RotateEvery time.Duration
	// Env, Title, and Command go into a cast's header; Env defaults to TERM=xterm-256color.
	Env     map[string]string
	Title   string
	Command string
}

// Recorder writes one session's file recordings, at most one at a time. The session feeds it every frame of its
// ordered stream; the recorder writes what the running recording's format keeps. It is safe for concurrent use.
type Recorder struct {
	cfg   Config
	clock Clock
	log   *slog.Logger

	mu       sync.Mutex
	rec      *active
	gen      uint64 // bumped by every start and end, so stale timers do nothing
	segments []api.Segment
	last     api.Recording
}

// active is the running recording.
type active struct {
	spec    api.RecordingSpec
	opts    StartOptions
	input   bool
	target  target
	started time.Time
	cols    int
	rows    int
	hidden  bool
	mode    *api.Mode

	// The secrets check (unless plain): pending holds the input of the line being typed, and echo the printable
	// output since its first key, until the line is decided. A line typed while the terminal hid input, or typed
	// without echo at a prompt promptRE matches, is a suspected secret; other lines without echo are marked
	// unechoed. Everything else is written as typed.
	plain       bool // spec.Passwords: every line as typed, no marks
	secrets     api.SecretMode
	promptRE    *regexp.Regexp
	sealer      *sealer
	outLine     []byte // the output's current line, for the prompt when Config.CursorLine is not set
	pending     []api.Input
	pendingLen  int
	echo        []byte
	held        []heldFrame // frames that came while the line waited, written after it (traces)
	heldBytes   int
	prompt      string // the cursor's line at the line's first key
	promptMatch bool   // prompt looks like it asks for a secret
	lineHidden  bool   // the terminal hid input while the line was typed
	altStart    bool   // the line started on the alternate screen
	entered     bool   // the line ended (Enter, interrupt); the program's answer decides it
	line        uint64 // counts decision timers, so a late decision acts only on its own
	decideTimer Stopper

	seg        int
	file       *os.File
	path       string
	enc        encoder
	fileStart  time.Time
	last       time.Duration
	sealed     int64 // bytes of this recording's earlier segments
	nextRotate int64

	maxTimer, rotateTimer Stopper
	// rotateAt is when the next timed rotation is due; zero without one.
	rotateAt time.Time
}

// New returns a Recorder with no recording running.
func New(cfg Config) *Recorder {
	if cfg.Base == "" {
		cfg.Base = "record"
	}
	if cfg.Limits == (api.Limits{}) {
		cfg.Limits = api.DefaultLimits()
	}
	if cfg.MaxSegments <= 0 {
		cfg.MaxSegments = DefaultMaxSegments
	}
	r := &Recorder{cfg: cfg, clock: cfg.Clock, log: cfg.Logger}
	if r.clock == nil {
		r.clock = SystemClock{}
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	return r
}

// notes are callbacks collected under the lock and run after it.
type notes struct {
	segments []api.Segment
	end      *api.Recording
}

func (r *Recorder) unlock(n *notes) {
	r.mu.Unlock()
	for _, s := range n.segments {
		if r.cfg.OnSegment != nil {
			r.cfg.OnSegment(s)
		}
	}
	if n.end != nil && r.cfg.OnEnd != nil {
		r.cfg.OnEnd(*n.end)
	}
}

// Active reports whether a recording runs.
func (r *Recorder) Active() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec != nil
}

// Status returns the recording state: the running recording, or the last one with its end reason.
func (r *Recorder) Status() api.Recording {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statusLocked()
}

func (r *Recorder) statusLocked() api.Recording {
	segs := slices.Clone(r.segments)
	a := r.rec
	if a == nil {
		st := r.last
		st.Segments, st.Policy = segs, r.cfg.Policy.Active()
		return st
	}
	return api.Recording{Active: true, Path: a.path, Format: a.spec.Format, Input: a.input, Secrets: a.secrets,
		Policy: r.cfg.Policy.Active(), Bytes: a.enc.bytes(), Started: a.started, Segments: segs}
}

// Start starts a recording. It fails with busy while one runs, bad_request for an invalid spec or path, forbidden
// for a path outside the recording directory without opts.AllowOutside, and internal when the file cannot be
// created. Spec.Until is the session's to evaluate: it calls Stop with api.RecordMet when a condition holds.
func (r *Recorder) Start(spec api.RecordingSpec, opts StartOptions) (api.Recording, error) {
	if err := spec.Validate(r.cfg.Limits); err != nil {
		return api.Recording{}, err
	}
	spec, err := r.cfg.Policy.Apply(spec)
	if err != nil {
		return api.Recording{}, err
	}
	if opts.Cols < 1 || opts.Cols > api.MaxCols || opts.Rows < 1 || opts.Rows > api.MaxRows {
		return api.Recording{}, api.Errorf(api.CodeInternal, "record: terminal size %dx%d", opts.Cols, opts.Rows)
	}
	if spec.Format == "" {
		spec.Format = api.RecordCast
	}
	if opts.Env == nil {
		opts.Env = map[string]string{"TERM": "xterm-256color"}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rec != nil {
		return api.Recording{}, api.Errorf(api.CodeBusy, "a recording already runs")
	}
	t, err := resolveTarget(r.cfg.Dir, r.cfg.Base, spec.Path, spec.Format, opts.AllowOutside)
	if err != nil {
		return api.Recording{}, err
	}
	a := &active{spec: spec, opts: opts, input: spec.Input || spec.Format == api.RecordTrace, target: t,
		started: r.clock.Now(), cols: opts.Cols, rows: opts.Rows}
	if err := a.setupSecrets(); err != nil {
		return api.Recording{}, err
	}
	if err := r.openNext(a, 1); err != nil {
		return api.Recording{}, err
	}
	a.nextRotate = spec.RotateBytes
	r.gen++
	r.rec = a
	gen := r.gen
	if spec.Max > 0 {
		a.maxTimer = r.clock.AfterFunc(spec.Max.Std(), func() { r.expire(gen) })
	}
	if opts.RotateEvery > 0 {
		r.armRotate(a, gen)
	}
	r.log.Info("recording started", "path", a.path, "format", spec.Format)
	return r.statusLocked(), nil
}

// openNext opens segment n or the next free number after it and writes the format's first line into it; on success
// the new file becomes a's current file. The previous file, if any, is left to the caller.
func (r *Recorder) openNext(a *active, n int) error {
	f, path, used, created, err := a.target.openSegment(n)
	if err != nil {
		return err
	}
	now := r.clock.Now()
	var enc encoder
	switch a.spec.Format {
	case api.RecordTrace:
		var tw *Trace
		if tw, err = NewTrace(f, TraceHeader{Cols: a.cols, Rows: a.rows, Started: now, Name: a.opts.Name}); err == nil {
			enc = traceEnc{tw}
			if a.mode != nil {
				err = tw.Frame(0, *a.mode)
			}
		}
	default:
		var c *Cast
		h := Header{Width: a.cols, Height: a.rows, Timestamp: now, Env: a.opts.Env, Title: a.opts.Title, Command: a.opts.Command}
		if c, err = NewCast(f, h); err == nil {
			enc = &castEnc{c: c, cols: a.cols, rows: a.rows}
		}
	}
	if err != nil {
		f.Close()
		if created {
			os.Remove(path)
		}
		return api.Errorf(api.CodeInternal, "cannot write %s: %v", path, err)
	}
	if old, ok := a.enc.(*castEnc); ok {
		enc.(*castEnc).c.carry = append(enc.(*castEnc).c.carry, old.c.carry...)
		old.c.carry = old.c.carry[:0]
	}
	a.seg, a.file, a.path, a.enc, a.fileStart, a.last = used, f, path, enc, now, 0
	return nil
}

// Feed records one frame of the session's ordered stream: output, redraws, resets, input, [Secret], resizes, modes,
// marks, command boundaries, and the exit frame, which ends the recording with reason ended. Other frames are
// ignored, and so is everything while no recording runs. Frames without a time of their own are stamped now.
func (r *Recorder) Feed(f api.Frame) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	a := r.rec
	if a == nil {
		return
	}
	switch v := f.(type) {
	case api.Exited:
		r.endLocked(a, api.RecordEnded, &v.Exit, true, &n)
		return
	case api.Mode:
		if v.HiddenInput != nil {
			a.hidden = *v.HiddenInput
		}
		entering := v.AltScreen && (a.mode == nil || !a.mode.AltScreen)
		a.mode = &v
		if entering && len(a.pending) > 0 && !r.decideLocked(a, &n) {
			return
		}
	case api.Resized:
		a.cols, a.rows = v.Cols, v.Rows
	case api.Reset:
		a.cols, a.rows = v.Cols, v.Rows
	case api.Redraw:
		a.followLine(v.Data)
	case api.Output:
		a.followLine(v.Data)
		if len(a.pending) > 0 {
			if i := bytes.IndexAny(v.Data, "\r\n"); a.entered && i >= 0 {
				// The program answered the Enter: the echo of the line is what came before its line break, never
				// the reply after it, which may hold the typed text by chance (a date, an address).
				a.echo, _ = echoOf(a.echo, v.Data[:i])
				r.holdFrame(a, f)
				r.decideLocked(a, &n)
				return
			}
			data := v.Data
			if k := bytes.LastIndexAny(data, "\r\n"); k >= 0 {
				// Output that breaks the line before Enter is no echo of it (a log line, a listing): the echo starts
				// again after the break, where a line editor draws the line anew.
				a.echo, data = nil, data[k+1:]
			}
			a.echo, _ = echoOf(a.echo, data)
		}
	case api.Input:
		if !a.input {
			return
		}
		if a.plain {
			break
		}
		if len(a.pending) == 0 && a.mode != nil && a.mode.AltScreen && !a.hidden {
			// A key typed into a full-screen program where nothing asks for a secret is written at once, so its
			// output keeps its timing.
			r.linePrompt(a)
			if !a.promptMatch {
				break
			}
		}
		r.holdLocked(a, v, &n)
		return
	case Secret:
		if !a.input {
			return
		}
		if len(a.pending) > 0 && !r.decideLocked(a, &n) {
			return
		}
	}
	if len(a.pending) > 0 && a.spec.Format == api.RecordTrace {
		// A trace keeps its order, a line typed before its echo: what comes while the line waits is held with it.
		r.holdFrame(a, f)
		if len(a.held) > maxHeld || a.heldBytes > maxHeldBytes {
			// Too much came while the line waited: it is decided now.
			r.decideLocked(a, &n)
		}
		return
	}
	if err := a.enc.frame(a.offset(frameTime(f, r.clock)), f); err != nil {
		r.log.Warn("recording failed", "path", a.path, "err", err)
		r.endLocked(a, api.RecordFailed, nil, true, &n)
		return
	}
	r.checkSize(a, &n)
}

// setupSecrets settles the recording's secrets mode: plain for spec.Passwords; else the spec's mode, seal when it
// names a key, else mark. The settled mode goes into the spec, so a resumed recording keeps it.
func (a *active) setupSecrets() error {
	if a.spec.Passwords {
		a.plain = true
		return nil
	}
	if a.spec.Secrets == "" && a.spec.SealKey != "" {
		a.spec.Secrets = api.SecretsSeal
	}
	if a.spec.Secrets == "" {
		a.spec.Secrets = api.SecretsMark
	}
	if a.spec.Secrets == api.SecretsSeal {
		if a.spec.SealKey == "" {
			return api.Invalid("secrets", "sealing needs a seal key: seal_key, or the server's policy")
		}
		s, err := newSealer(a.spec.SealKey)
		if err != nil {
			return api.Invalid("seal_key", "%v", err)
		}
		a.sealer = s
	}
	pattern := a.spec.SecretPrompt
	if pattern == "" {
		pattern = api.DefaultSecretPrompt
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return api.Invalid("secret_prompt", "%v", err)
	}
	a.secrets, a.promptRE = a.spec.Secrets, re
	return nil
}

// maxPrompt bounds the prompt text a typed line keeps, its end kept.
const maxPrompt = 256

// followLine keeps the output's current line: the printable text after the last line break.
func (a *active) followLine(b []byte) {
	if k := bytes.LastIndexAny(b, "\r\n"); k >= 0 {
		a.outLine, b = a.outLine[:0], b[k+1:]
	}
	a.outLine, _ = echoOf(a.outLine, b)
	if len(a.outLine) > 2*maxPrompt {
		a.outLine = append(a.outLine[:0], a.outLine[len(a.outLine)-maxPrompt:]...)
	}
}

// linePrompt settles the prompt a line starting now answers: the cursor's screen line (Config.CursorLine) or the
// output's current line, whichever asks for a secret, else the first.
func (r *Recorder) linePrompt(a *active) {
	lines := r.promptLines(a)
	a.prompt, a.promptMatch = lines[0], false
	r.matchPrompt(a, lines)
}

// matchPrompt looks again for a prompt asking for a secret, which may have come after the line's first key (typed
// ahead over a slow link); a match is kept.
func (r *Recorder) matchPrompt(a *active, lines []string) {
	if a.promptMatch {
		return
	}
	if lines == nil {
		lines = r.promptLines(a)
	}
	for _, l := range lines {
		if a.promptRE.MatchString(l) {
			a.prompt, a.promptMatch = l, true
			return
		}
	}
}

func (r *Recorder) promptLines(a *active) []string {
	var lines []string
	if r.cfg.CursorLine != nil {
		lines = append(lines, cleanPrompt(r.cfg.CursorLine()))
	}
	return append(lines, cleanPrompt(string(a.outLine)))
}

// cleanPrompt returns a prompt line without control characters and surrounding blanks, its last maxPrompt bytes.
func cleanPrompt(line string) string {
	line = strings.TrimSpace(strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f || c >= 0x80 && c < 0xa0 {
			return -1
		}
		return c
	}, strings.ToValidUTF8(line, "\uFFFD")))
	if len(line) > maxPrompt {
		cut := len(line) - maxPrompt
		for cut < len(line) && !utf8.RuneStart(line[cut]) {
			cut++
		}
		line = line[cut:]
	}
	return line
}

// Bounds of a line held for its echo: its input, the frames that came meanwhile, and the output searched for the
// echo; past them the line is decided at once. decideAfter is how long a line waits after its Enter for the program's
// answer.
const (
	maxPending   = 4096
	maxHeld      = 1024
	maxHeldBytes = 1 << 20
	maxEcho      = 16384
	decideAfter  = 500 * time.Millisecond
)

// holdLocked adds typed input to the line waiting for its decision. A line that already ended (Enter) is decided
// first, so each line is judged by its own echo, and so is a line typed before the terminal hid input or showed it
// again. A line that can be no secret (the terminal shows input and the prompt asks for none) waits only while keys
// come, so keys typed into a full-screen program are written soon.
func (r *Recorder) holdLocked(a *active, in api.Input, n *notes) {
	if len(a.pending) > 0 && (a.entered || a.hidden != a.lineHidden) && !r.decideLocked(a, n) {
		return
	}
	if len(a.pending) == 0 {
		r.linePrompt(a)
		a.lineHidden = a.hidden
		a.altStart = a.mode != nil && a.mode.AltScreen
	}
	a.pending = append(a.pending, api.Input{Data: bytes.Clone(in.Data), Time: frameTime(in, r.clock)})
	a.pendingLen += len(in.Data)
	if a.pendingLen > maxPending {
		r.decideLocked(a, n)
		return
	}
	if a.decideTimer != nil {
		a.decideTimer.Stop()
		a.decideTimer = nil
	}
	// Enter ends a line, and so do the keys that make a shell drop it (interrupt, end of file, suspend, quit): what
	// follows is judged by its own echo.
	_, end := typedKeys(nil, in.Data)
	if end {
		a.entered = true
		r.matchPrompt(a, nil)
	}
	if end || !a.lineHidden && !a.promptMatch {
		a.line++
		line, gen := a.line, r.gen
		a.decideTimer = r.clock.AfterFunc(decideAfter, func() { r.decideLate(gen, line) })
	}
}

// decideLate decides a line whose Enter got no answer from the program in time, or a line that can be no secret
// after a pause in typing.
func (r *Recorder) decideLate(gen, line uint64) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	decided := false
	if a := r.rec; a != nil && r.gen == gen && a.line == line && len(a.pending) > 0 {
		r.decideLocked(a, &n)
		decided = true
	}
	if decided && r.cfg.onDecide != nil {
		r.mu.Unlock()
		r.cfg.onDecide()
		r.mu.Lock()
	}
}

// decideLocked writes the waiting line and what was held with it. It reports false when the recording ended on a
// write error.
func (r *Recorder) decideLocked(a *active, n *notes) bool {
	for _, h := range r.takePending(a) {
		if err := a.enc.frame(a.offset(h.at), h.f); err != nil {
			r.log.Warn("recording failed", "path", a.path, "err", err)
			r.endLocked(a, api.RecordFailed, nil, true, n)
			return false
		}
	}
	r.checkSize(a, n)
	return r.rec == a
}

// heldFrame is a frame held with a waiting line, with the time it came.
type heldFrame struct {
	f  api.Frame
	at time.Time
}

// holdFrame holds a frame with the waiting line, stamped now unless it carries its own time.
func (r *Recorder) holdFrame(a *active, f api.Frame) {
	a.held = append(a.held, heldFrame{f: f, at: frameTime(f, r.clock)})
	switch v := f.(type) {
	case api.Output:
		a.heldBytes += len(v.Data)
	case api.Redraw:
		a.heldBytes += len(v.Data)
	}
}

// takePending empties the waiting line and returns its frames, then the frames held with it. A suspected secret
// (typed while the terminal hid input, or ended without echo at a prompt asking for a secret) becomes one frame by
// the secrets mode: a marked TypedLine, a sealed one, or a Secret placeholder. Another line that ended without echo
// outside the alternate screen becomes a TypedLine marked unechoed; every other line is written key by key.
func (r *Recorder) takePending(a *active) []heldFrame {
	if len(a.pending) > 0 {
		// Only the recorder's own view: a timer decides lines too, and Config.CursorLine is for the session's loop.
		r.matchPrompt(a, []string{cleanPrompt(string(a.outLine))})
	}
	pending, held, echo, entered := a.pending, a.held, a.echo, a.entered
	a.pending, a.held, a.pendingLen, a.heldBytes, a.echo, a.entered = nil, nil, 0, 0, nil, false
	a.line++ // a timer armed for this line does nothing to the next
	if a.decideTimer != nil {
		a.decideTimer.Stop()
		a.decideTimer = nil
	}
	frames := make([]heldFrame, 0, len(pending)+len(held))
	if len(pending) > 0 {
		var typed, data []byte
		for _, in := range pending {
			typed, _ = typedKeys(typed, in.Data)
			data = append(data, in.Data...)
		}
		// A secret's echo must show the typed text itself (masks such as "***" are no echo of it); a line counts as
		// unechoed only when the program printed nothing at all, so Tab completion and other editing stay unmarked.
		echoed := echoEndsWith(echo, typed)
		// A line cut before its Enter at such a prompt (the recording ends, too much output, a secret step) counts
		// too: it may be the first part of a password.
		secret := len(typed) > 0 && (a.lineHidden || !echoed && a.promptMatch)
		at := pending[0].Time
		unechoed := !secret && entered && len(typed) > 0 && len(bytes.TrimSpace(echo)) == 0 && !a.altStart
		if !secret && !unechoed {
			for _, in := range pending {
				frames = append(frames, heldFrame{f: in, at: in.Time})
			}
			return append(frames, held...)
		}
		// A huge marked line (a paste) goes out in parts, so no frame of a live stream outgrows its limit.
		for len(data) > 0 {
			part := data[:min(len(data), maxMarked)]
			data = data[len(part):]
			frames = append(frames, heldFrame{f: r.markLine(a, at, part, secret), at: at})
		}
	}
	return append(frames, held...)
}

// maxMarked bounds the bytes of one marked line; a longer one is written in parts.
const maxMarked = 256 << 10

// markLine returns the frame of a marked line by the secrets mode: a dropped, sealed, or marked secret, or an
// unechoed line.
func (r *Recorder) markLine(a *active, at time.Time, data []byte, secret bool) api.Frame {
	switch {
	case !secret:
		return TypedLine{Time: at, Data: data, Mark: MarkUnechoed}
	case a.secrets == api.SecretsDrop:
		return Secret{Time: at, Prompt: a.prompt}
	case a.secrets == api.SecretsSeal:
		// Sealing fails only on a broken key or random source; the line is then left out, never written plain.
		sealed, err := a.sealer.seal(data)
		if err != nil {
			r.log.Warn("sealing a secret line failed; it is left out", "path", a.path, "err", err)
			return Secret{Time: at, Prompt: a.prompt}
		}
		return TypedLine{Time: at, Mark: MarkSecret, Prompt: a.prompt, Sealed: sealed}
	}
	return TypedLine{Time: at, Data: data, Mark: MarkSecret, Prompt: a.prompt}
}

// LimitMarkLabel labels the mark a recording ends with when it reaches the server's size cap (Config.MaxBytes).
const LimitMarkLabel = "recording limit reached"

// checkSize applies MaxBytes and RotateBytes after a write.
func (r *Recorder) checkSize(a *active, n *notes) {
	size := a.enc.bytes()
	if r.cfg.MaxBytes > 0 && a.sealed+size >= r.cfg.MaxBytes {
		now := r.clock.Now()
		if err := a.enc.frame(a.offset(now), api.Marked{Label: LimitMarkLabel, At: now}); err != nil {
			r.log.Warn("marking the end of a recording at its size cap failed", "path", a.path, "err", err)
		}
		r.endLocked(a, api.RecordLimit, nil, true, n)
		return
	}
	if a.nextRotate > 0 && size >= a.nextRotate {
		if _, err := r.rotateLocked(a, n); err != nil {
			// Keep writing to the current file and try again once it has grown by another RotateBytes.
			r.log.Warn("recording rotation failed", "path", a.path, "err", err)
			a.nextRotate += a.spec.RotateBytes
			return
		}
		a.nextRotate = a.spec.RotateBytes
	}
}

// Rotate seals the current file and continues in the next segment. The answer carries the sealed segment in
// Previous, and SealError when sealing it failed (the new segment runs anyway). It fails with no_recording when
// none runs, and internal when the next file cannot be created (the current one keeps recording).
func (r *Recorder) Rotate() (api.Recording, error) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	a := r.rec
	if a == nil {
		return api.Recording{}, api.Errorf(api.CodeNoRecording, "no recording runs")
	}
	return r.rotateLocked(a, &n)
}

func (r *Recorder) rotateLocked(a *active, n *notes) (api.Recording, error) {
	oldFile, oldPath, oldEnc, oldStart := a.file, a.path, a.enc, a.fileStart
	at := a.offset(r.clock.Now())
	if err := r.openNext(a, a.seg+1); err != nil {
		return api.Recording{}, err
	}
	seg, sealErr := r.seal(oldFile, oldPath, oldEnc, oldStart, at, api.RecordRotate, nil)
	a.sealed += seg.Bytes
	r.addSegment(seg, n)
	st := r.statusLocked()
	st.Previous = &seg
	if sealErr != nil {
		st.SealError = sealErr.Error()
		r.log.Warn("sealing a recording segment failed", "path", oldPath, "err", sealErr)
	}
	return st, nil
}

// SetPolicy replaces the server's floor (Config.Policy) for the recordings that start from now on. A running
// recording that records less than the new floor asks for continues under it in a new segment: the current
// segment is sealed with reason rotate, and the next records with the mode, seal key, and input the floor requires,
// in place of the spec's own weaker or no longer allowed choices. It reports whether the running recording changed;
// when it cannot follow the policy at all, it fails and the caller stops it.
func (r *Recorder) SetPolicy(p api.RecordPolicy) (bool, error) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	r.cfg.Policy = p
	a := r.rec
	if a == nil {
		return false, nil
	}
	spec, err := p.Apply(a.spec)
	if err != nil {
		// Drop the spec's own choices the floor refuses: passwords, its prompt pattern, another seal key, and a
		// weaker mode (kept when it is at least as strong).
		base := a.spec
		base.Passwords, base.SecretPrompt = false, ""
		if p.SealKey != "" || len(p.AllowSecrets) > 0 && !slices.Contains(p.AllowSecrets, api.SecretsSeal) {
			base.SealKey = ""
		}
		if spec, err = p.Apply(base); err != nil {
			base.Secrets = ""
			if spec, err = p.Apply(base); err != nil {
				return false, err
			}
		}
	}
	if a.spec.Format == api.RecordTrace {
		spec.Input = a.spec.Input // a trace records input anyway
	}
	if SameSecrets(spec, a.spec) {
		return false, nil
	}
	next := &active{spec: spec}
	if err := next.setupSecrets(); err != nil {
		return false, err
	}
	// Lines still waiting for a decision belong to the old segment, under the old rules.
	for _, h := range r.takePending(a) {
		_ = a.enc.frame(a.offset(h.at), h.f)
	}
	a.spec, a.input = next.spec, next.spec.Input || next.spec.Format == api.RecordTrace
	a.plain, a.secrets, a.promptRE, a.sealer = next.plain, next.secrets, next.promptRE, next.sealer
	if _, err := r.rotateLocked(a, &n); err != nil {
		// The new rules hold in the current file from here on.
		r.log.Warn("starting a segment under the new recording policy failed", "path", a.path, "err", err)
	}
	r.log.Info("the recording follows a stricter policy now", "path", a.path, "secrets", a.secrets, "input", a.input)
	return true, nil
}

// SameSecrets reports whether two recording specs record typed input alike: the same input, secrets mode, seal key,
// prompt pattern, and passwords choice.
func SameSecrets(x, y api.RecordingSpec) bool {
	return x.Input == y.Input && x.Passwords == y.Passwords && x.Secrets == y.Secrets && x.SealKey == y.SealKey &&
		x.SecretPrompt == y.SecretPrompt
}

// Stop ends the running recording with reason (api.RecordRequest for a client's stop, api.RecordMet when one of
// the spec's Until conditions held, api.RecordEnded when the session ended without an exit frame). It returns the
// final state with the reason, or fails with no_recording.
func (r *Recorder) Stop(reason api.RecordReason) (api.Recording, error) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	a := r.rec
	if a == nil {
		return api.Recording{}, api.Errorf(api.CodeNoRecording, "no recording runs")
	}
	return r.endLocked(a, reason, nil, false, &n), nil
}

// endLocked finishes and closes the current file, records its segment, and clears the running recording. Unasked
// ends are reported through OnEnd.
func (r *Recorder) endLocked(a *active, reason api.RecordReason, exit *api.Exit, unasked bool, n *notes) api.Recording {
	// A line still waiting for its echo is decided now; a write error here changes nothing, the recording ends.
	for _, h := range r.takePending(a) {
		_ = a.enc.frame(a.offset(h.at), h.f)
	}
	for _, t := range []Stopper{a.maxTimer, a.rotateTimer} {
		if t != nil {
			t.Stop()
		}
	}
	r.gen++
	r.rec = nil
	seg, err := r.seal(a.file, a.path, a.enc, a.fileStart, a.offset(r.clock.Now()), reason, exit)
	if err != nil && reason != api.RecordFailed {
		r.log.Warn("closing a recording failed", "path", a.path, "err", err)
		reason, seg.Reason = api.RecordFailed, api.RecordFailed
	}
	r.addSegment(seg, n)
	r.last = api.Recording{Path: a.path, Format: a.spec.Format, Input: a.input, Started: a.started, Reason: reason}
	st := r.statusLocked()
	if unasked {
		n.end = &st
	}
	r.log.Info("recording ended", "path", a.path, "reason", reason)
	return st
}

// seal writes the format's end into a file, flushes it to disk, and closes it.
func (r *Recorder) seal(f *os.File, path string, enc encoder, start time.Time, at time.Duration, reason api.RecordReason, exit *api.Exit) (api.Segment, error) {
	err := enc.finish(at, reason, exit)
	if serr := f.Sync(); err == nil {
		err = serr
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	seg := api.Segment{Path: path, Bytes: enc.bytes(), Started: start, Ended: r.clock.Now(), Reason: reason}
	if err != nil {
		seg.Reason = api.RecordFailed
	}
	return seg, err
}

func (r *Recorder) addSegment(seg api.Segment, n *notes) {
	if len(r.segments) >= r.cfg.MaxSegments {
		r.segments = slices.Delete(r.segments, 0, len(r.segments)-r.cfg.MaxSegments+1)
	}
	r.segments = append(r.segments, seg)
	n.segments = append(n.segments, seg)
}

// expire ends the recording of generation gen because its Max passed.
func (r *Recorder) expire(gen uint64) {
	var n notes
	r.mu.Lock()
	defer r.unlock(&n)
	if r.rec != nil && r.gen == gen {
		r.endLocked(r.rec, api.RecordMax, nil, true, &n)
	}
}

// armRotate schedules the next time-based rotation of the recording of generation gen.
func (r *Recorder) armRotate(a *active, gen uint64) {
	r.armRotateIn(a, gen, a.opts.RotateEvery)
}

// armRotateIn schedules the next time-based rotation d from now.
func (r *Recorder) armRotateIn(a *active, gen uint64, d time.Duration) {
	a.rotateAt = r.clock.Now().Add(d)
	a.rotateTimer = r.clock.AfterFunc(d, func() {
		var n notes
		r.mu.Lock()
		defer r.unlock(&n)
		if r.rec != a || r.gen != gen {
			return
		}
		if _, err := r.rotateLocked(a, &n); err != nil {
			r.log.Warn("recording rotation failed", "path", a.path, "err", err)
		}
		r.armRotate(a, gen)
	})
}

// offset turns an absolute time into an offset in the current file, never earlier than the last one written.
func (a *active) offset(t time.Time) time.Duration {
	d := max(t.Sub(a.fileStart), a.last)
	a.last = d
	return d
}

// frameTime returns the time a frame carries, or now.
func frameTime(f api.Frame, c Clock) time.Time {
	var t time.Time
	switch v := f.(type) {
	case api.Output:
		t = v.Time
	case api.Redraw:
		t = v.Time
	case api.Input:
		t = v.Time
	case Secret:
		t = v.Time
	case TypedLine:
		t = v.Time
	case api.Marked:
		t = v.At
	case api.CommandMark:
		t = v.At
	}
	if t.IsZero() {
		return c.Now()
	}
	return t
}

// encoder is a recording format as the Recorder uses it.
type encoder interface {
	frame(at time.Duration, f api.Frame) error
	finish(at time.Duration, reason api.RecordReason, exit *api.Exit) error
	bytes() int64
}

// castEnc maps frames onto asciicast v2 events: output and redraws as "o", input as "i", secret input as a marker,
// size changes as "r", and marks as "m". Modes and command boundaries have no cast event.
type castEnc struct {
	c          *Cast
	cols, rows int
}

func (e *castEnc) frame(at time.Duration, f api.Frame) error {
	switch v := f.(type) {
	case api.Output:
		return e.c.Output(at, v.Data)
	case api.Redraw:
		return e.c.Output(at, v.Data)
	case api.Input:
		return e.c.Input(at, v.Data)
	case Secret, TypedLine:
		return e.c.Typed(at, f)
	case api.Resized:
		return e.resize(at, v.Cols, v.Rows, true)
	case api.Reset:
		return e.resize(at, v.Cols, v.Rows, false)
	case api.Marked:
		return e.c.Marker(at, MarkLabel(v.Label))
	}
	return nil
}

func (e *castEnc) resize(at time.Duration, cols, rows int, always bool) error {
	if !always && cols == e.cols && rows == e.rows {
		return nil
	}
	e.cols, e.rows = cols, rows
	return e.c.Resize(at, cols, rows)
}

func (e *castEnc) finish(at time.Duration, _ api.RecordReason, _ *api.Exit) error {
	return e.c.Flush(at)
}

func (e *castEnc) bytes() int64 { return e.c.Bytes() }

type traceEnc struct{ t *Trace }

func (e traceEnc) frame(at time.Duration, f api.Frame) error { return e.t.Frame(at, f) }

func (e traceEnc) finish(at time.Duration, reason api.RecordReason, exit *api.Exit) error {
	return e.t.Stop(at, reason, exit)
}

func (e traceEnc) bytes() int64 { return e.t.Bytes() }
