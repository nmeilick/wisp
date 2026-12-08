package session

import (
	"log/slog"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/stream"
)

// Defaults for Config fields left at zero.
const (
	DefaultStopGrace      = 2 * time.Second
	DefaultStallTimeout   = 5 * time.Second
	DefaultLeaseWait      = 5 * time.Second
	DefaultSampleInterval = 250 * time.Millisecond
	DefaultRingBytes      = 256 << 10
	DefaultQueueBytes     = 1 << 20
	DefaultLiveRetain     = 16 << 20
	DefaultEnvPrefix      = "WISP_"
)

// Clock is the time source of a session: timestamps, wait deadlines, sleep steps, and the idle, lifetime, lease,
// and grace limits. Tests inject a fake one.
type Clock = stream.Clock

// Config configures a session. Spec is the only required field.
type Config struct {
	// Spec describes the session. It is validated against Limits.
	Spec api.Spec
	// ID is the session's ID; zero generates one.
	ID api.ID
	// Number is the session's short number, as the owning service assigns it.
	Number int
	// Created is the creation time; zero means now.
	Created time.Time

	Logger *slog.Logger
	// Clock is the time source; nil means the system clock.
	Clock Clock
	// Limits bound requests; the zero value means api.DefaultLimits.
	Limits api.Limits
	// MaxAttach limits the session's open attach streams (any role); zero means no limit. More fail with
	// viewer_limit.
	MaxAttach int
	// Admit, when set, is asked before a stream opens, so a service can enforce limits across sessions (viewers,
	// streams per principal). It returns a release function called when the stream ends, or an *api.Error of class
	// limit.
	Admit func(kind api.StreamKind, role api.AttachRole) (release func(), err error)

	// Clipboard is the clipboard policy for sessions whose spec leaves it empty; zero means api.ClipboardStrip.
	Clipboard api.Clipboard
	// Scrollback is the history size in bytes for specs that leave it at zero; zero keeps the engine's default.
	Scrollback int64
	// Colors are the default colors a session reports to its program's color queries (OSC 10, 11, and 12) while
	// neither its spec nor a writer (AcquireOptions.Colors) gave others; zero colors take term.DefaultColors, light
	// text on a dark background.
	Colors api.Colors
	// MemoryCap caps the terminal engine's memory for specs whose Limits.Memory is zero; zero means
	// vt.DefaultMemoryCap (1 GiB).
	MemoryCap int64
	// Env configures the program's environment.
	Env EnvConfig

	// Record configures file recordings.
	Record RecordConfig
	// Ring keeps the raw output for attach resumes; nil keeps the newest RingBytes in memory.
	Ring Ring
	// RingBytes sizes the default ring; zero means DefaultRingBytes.
	RingBytes int
	// QueueBytes is the outbound budget of each attach stream; zero means DefaultQueueBytes.
	QueueBytes int
	// LiveRetainBytes is how much a live recording stream (AttachOptions with Timestamps, or OnSlowRetain) keeps
	// queued in memory for a reader that falls behind before it drops the queue and reports a gap; zero means
	// DefaultLiveRetain. A reader that reconnects resumes from the ring instead (RingBytes). A manager also caps what
	// all streams and each principal's keep together (service.Config.LiveRetainTotal and LiveRetainShare) and lowers
	// AttachOptions.RetainBytes to match.
	LiveRetainBytes int

	// Sink receives the session's events: changed sections and discrete events. It is called on the session's own
	// goroutine and must not block or call back into the session.
	Sink func(Event)

	// StopGrace is the grace period of stops that give none; zero means DefaultStopGrace.
	StopGrace time.Duration
	// StallTimeout is how long input may wait for the program to read before it fails with stalled; zero means
	// DefaultStallTimeout.
	StallTimeout time.Duration
	// LeaseWait is how long a leased session waits for its first end-on-close stream; zero means DefaultLeaseWait.
	LeaseWait time.Duration
	// SampleInterval is how often an idle PTY is sampled for its foreground process and line discipline; zero means
	// DefaultSampleInterval. Output and input trigger extra samples.
	SampleInterval time.Duration
}

// EnvConfig shapes the environment of a session's program.
type EnvConfig struct {
	// Prefix starts every wisp environment variable; zero means DefaultEnvPrefix.
	Prefix string
	// NoSessionVar leaves out the session identity variable (Prefix + "SESSION", which holds the session ID), so a
	// host can pass its own.
	NoSessionVar bool
	// Base is the environment every program starts from, before the spec's entries. Nil copies a few
	// non-secret variables of the current process: PATH, HOME, USER, LOGNAME, SHELL, LANG, the LC_ variables, TZ,
	// TMPDIR, and on Windows the system variables programs need.
	Base []string
	// Inherited is the environment a spec with InheritEnv starts from; nil means the current process's environment.
	Inherited []string
	// Strip names further variables that never reach programs, besides wisp's own credentials (variables with the
	// prefix whose names contain TOKEN, SECRET, PASSWORD, CREDENTIAL, or AUTH).
	Strip []string
	// Term is the TERM value; zero means "xterm-256color".
	Term string
}

// RecordConfig configures a session's file recordings.
type RecordConfig struct {
	// Dir is the recording directory for recordings without a path; empty means recordings need a path.
	Dir string
	// Base names numbered files in Dir; empty means "record".
	Base string
	// MaxBytes ends a recording (reason limit, with a mark) once its segments together reach this size, whoever
	// started it; zero means no limit.
	MaxBytes int64
	// RotateEvery starts a new segment at this interval; zero never rotates by time.
	RotateEvery time.Duration
	// AllowOutsideDir lets a recording path lie outside Dir. Without it only paths inside Dir are accepted, so a
	// client cannot make the server write a recording anywhere else. With it any absolute path is accepted, and the
	// owning service still checks the record.file action before it passes a client's path on.
	AllowOutsideDir bool
	// Policy is the server's floor for recordings of typed input, file recordings and live recording streams alike;
	// only the server's own configuration sets it.
	Policy api.RecordPolicy
}

// Event is something that happened to a session, for a service's events stream.
type Event struct {
	// ID is the session's ID.
	ID api.ID
	// Sections lists the sections of the session object that changed; empty for a discrete event.
	Sections []api.Section
	// Seq is the session's seq after the change.
	Seq uint64
	// Happened is a discrete event (bell, notification, alert hit, finished command); its Cursor is empty.
	Happened *api.Happened
	// Removed reports that the session was removed.
	Removed bool
}

func (c *Config) fill() {
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.Clock == nil {
		c.Clock = stream.SystemClock()
	}
	if c.Limits == (api.Limits{}) {
		c.Limits = api.DefaultLimits()
	}
	if c.Clipboard == "" {
		c.Clipboard = api.ClipboardStrip
	}
	if c.RingBytes <= 0 {
		c.RingBytes = DefaultRingBytes
	}
	if c.QueueBytes <= 0 {
		c.QueueBytes = DefaultQueueBytes
	}
	if c.LiveRetainBytes <= 0 {
		c.LiveRetainBytes = DefaultLiveRetain
	}
	if c.StopGrace <= 0 {
		c.StopGrace = DefaultStopGrace
	}
	if c.StallTimeout <= 0 {
		c.StallTimeout = DefaultStallTimeout
	}
	if c.LeaseWait <= 0 {
		c.LeaseWait = DefaultLeaseWait
	}
	if c.SampleInterval <= 0 {
		c.SampleInterval = DefaultSampleInterval
	}
	if c.Env.Prefix == "" {
		c.Env.Prefix = DefaultEnvPrefix
	}
	if c.Env.Term == "" {
		c.Env.Term = "xterm-256color"
	}
}
