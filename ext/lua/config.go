package lua

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// Config describes one extension and what it may reach.
type Config struct {
	// Name names the extension in logs, errors, and its topics label.
	Name string
	// Modules are the extension's sources. The first is the main chunk; the others load with require(name) (or
	// wisp.require), by name with or without a ".lua" suffix. Nothing else can be loaded.
	Modules []Module

	// Service is where the extension's sessions live. It may be nil for an extension that only draws.
	Service wisp.Service
	// Authorizer decides every call that reads or acts on a session or group, as Action on Target for Principal.
	// It is required: an extension's permissions are exactly what the authorizer grants its principal.
	Authorizer wisp.Authorizer
	// Principal is the extension's identity for the authorizer.
	Principal api.Principal

	// Group scopes the extension to a group's members. With Session instead, it is scoped to that one session
	// (wisp.group is then nil). With neither, it reaches no session.
	Group   string
	Session api.ID
	// Front is the member wisp.status() without an argument describes: the one the view shows first.
	Front string
	// Keyboard asks for the group's keyboard on the topics stream; without it the extension draws but its acting
	// calls are refused.
	Keyboard bool
	// Topics, when set, is the group's topics stream opened by the host as a display; the runtime owns it from
	// then on. When nil and Group is set, the runtime opens its own display stream.
	Topics wisp.TopicStream
	// NoTopics keeps a group's extension off the group's topics: it opens no display stream, never asks for the
	// keyboard, and keeps wisp.state in memory. The view's built-in layout and rail run so; they only draw, place,
	// and focus.
	NoTopics bool

	// UI is the drawn view; nil runs the extension headless.
	UI UI
	// Launcher, set only for the built-in launcher, adds the launcher table with its host actions.
	Launcher Launcher
	// State keeps wisp.state across views; nil keeps it in memory for this runtime only.
	State StateStore

	// Budget limits each callback; zero fields take the defaults.
	Budget Budget
	// IdleAfter is how long a member's screen text must stay unchanged before the idle event; zero means 5 s.
	IdleAfter time.Duration
	// Clock drives timers and wisp.now; nil uses the real clock.
	Clock Clock
	// ReconnectFor is how long the runtime tries to open its streams again after the server went away (a manager
	// being replaced); zero means two minutes. An in-process server that was shut down (api.CodeClosed) stops them
	// at once.
	ReconnectFor time.Duration
	// Logger receives the extension's print and warn output and its failures; nil discards them.
	Logger *slog.Logger
	// OnDisable, when set, is called once when the extension is disabled: on the runtime's goroutine, or on the
	// watchdog's when a callback is stuck.
	OnDisable func(error)
}

// Module is one Lua source of an extension.
type Module struct {
	Name   string
	Source string
}

// Budget limits each callback. A callback that breaks a limit is aborted at once, whatever pcall or coroutines it
// runs under; Violations aborts within Window disable the extension.
type Budget struct {
	// Time is the wall time one callback may run, not counting the time it waits for servers; default 50 ms.
	Time time.Duration
	// CPU bounds the VM ticks of one callback, a backstop that also bounds Lua patterns; default 50 million.
	CPU uint64
	// Memory bounds the bytes one callback allocates; default 32 MiB.
	Memory uint64
	// Retained bounds the estimated size of what the extension keeps between callbacks; default 32 MiB. Exceeding it
	// disables the extension at once.
	Retained uint64
	// Stuck is how long one callback may hold the runtime where the budgets cannot stop it (a host call that blocks)
	// before the extension is abandoned; default 500 ms, and never less than twice Time, so that a callback the time
	// budget can stop is not abandoned first.
	Stuck time.Duration
	// Violations within Window disable the extension; defaults 3 and 10 s.
	Violations int
	Window     time.Duration
}

func (b Budget) withDefaults() Budget {
	if b.Time <= 0 {
		b.Time = 50 * time.Millisecond
	}
	if b.CPU == 0 {
		b.CPU = 50_000_000
	}
	if b.Memory == 0 {
		b.Memory = 32 << 20
	}
	if b.Retained == 0 {
		b.Retained = 32 << 20
	}
	if b.Stuck <= 0 {
		b.Stuck = 500 * time.Millisecond
	}
	b.Stuck = max(b.Stuck, 2*b.Time)
	if b.Violations <= 0 {
		b.Violations = 3
	}
	if b.Window <= 0 {
		b.Window = 10 * time.Second
	}
	return b
}

// Clock is the time source of timers and wisp.now. Tests use a fake one.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f in its own goroutine after d, unless stopped first.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a pending AfterFunc call.
type Timer interface {
	// Stop prevents the call if it has not started.
	Stop() bool
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }

// StateStore keeps an extension's wisp.state, a JSON object of at most 64 KiB, across views and restarts.
type StateStore interface {
	Load(ctx context.Context) ([]byte, error)
	Save(ctx context.Context, data []byte) error
}

const maxStateBytes = 64 << 10

func (c *Config) check() error {
	if err := api.CheckName(c.Name); err != nil {
		return fmt.Errorf("extension name: %w", err)
	}
	if len(c.Modules) == 0 {
		return errors.New("an extension needs at least one module")
	}
	seen := map[string]bool{}
	for _, m := range c.Modules {
		n := moduleName(m.Name)
		if err := api.CheckName(n); err != nil {
			return fmt.Errorf("module name %q: %w", m.Name, err)
		}
		if seen[n] {
			return fmt.Errorf("module %q is listed twice", n)
		}
		seen[n] = true
	}
	if c.Authorizer == nil {
		return errors.New("an extension needs an authorizer")
	}
	if c.Group != "" && c.Session != "" {
		return errors.New("an extension is scoped to a group or a session, not both")
	}
	if c.Group != "" {
		if err := api.CheckName(c.Group); err != nil {
			return fmt.Errorf("group: %w", err)
		}
	}
	return nil
}
