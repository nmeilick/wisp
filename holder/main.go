package holder

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/internal/execsig"
	"github.com/nmeilick/wisp/holder/proto"
	"github.com/nmeilick/wisp/pty"
)

// HolderArg is the first argument of a process started as a holder. The second names the mode.
const HolderArg = execsig.Arg

// Holder modes.
const (
	// modeRun starts a new holder; its params arrive as JSON on stdin and it reports readiness on stdout.
	modeRun = "run"
	// modeCheck is the canary of a self-upgrade: it decodes the state on stdin and prints "ok".
	modeCheck = "check"
	// modeResume continues a holder in a new image after execve; the third argument is the handoff descriptor.
	modeResume = execsig.Resume
)

// maxParams bounds the params a new holder reads from stdin.
const maxParams = 16 << 20

// IsHolderInvocation reports whether a process with these arguments (os.Args) was started as a holder, in which
// case the host's main calls Main and exits with its result before doing anything else.
func IsHolderInvocation(args []string) bool {
	return len(args) >= 3 && args[1] == HolderArg
}

// MainConfig configures Main.
type MainConfig struct {
	// Factory creates the hosted session; nil means SessionFactory.
	Factory Factory
	// Version is the host's software version.
	Version string
	// Logger receives the holder's logs; nil writes text logs to stderr, which Spawn points at the holder's log.
	Logger *slog.Logger
	// Args are the process's arguments; nil means os.Args.
	Args []string

	// breakResume makes a resumed image fail before restoring, and resumeDelay makes it wait before it starts, for
	// tests of the way back and of signals during the exec.
	breakResume bool
	resumeDelay time.Duration
}

// readyMsg is the line a new holder writes to stdout when it serves or failed to start.
type readyMsg struct {
	PID   int        `json:"pid"`
	Info  proto.Info `json:"info,omitzero"`
	Error *api.Error `json:"error,omitzero"`
}

// Main runs the holder role of a process started by Spawn (or by a holder's self-upgrade) and returns the process's
// exit code. The caller exits with it.
func Main(mc MainConfig) int {
	args := mc.Args
	if args == nil {
		args = os.Args
	}
	if !IsHolderInvocation(args) {
		fmt.Fprintln(os.Stderr, "holder: not started as a holder")
		return 2
	}
	if mc.Logger == nil {
		mc.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	log := mc.Logger
	switch args[2] {
	case modeCheck:
		return mainCheck(mc)
	case modeRun, modeResume:
	default:
		fmt.Fprintf(os.Stderr, "holder: unknown mode %q\n", args[2])
		return 2
	}
	if err := pty.Harden(); err != nil {
		log.Warn("hardening the holder failed", "err", err)
	}
	if err := bindLifetime(); err != nil {
		log.Warn("the holder's children may outlive it", "err", err)
	}
	if args[2] == modeResume {
		// Stands for the start of a large host binary, whose signals only package execsig catches.
		time.Sleep(mc.resumeDelay)
	}
	sg := handleSignals()
	ctx := context.Background()
	if args[2] == modeResume {
		if len(args) < 4 {
			log.Error("resume needs a handoff descriptor")
			return 2
		}
		fd, err := strconv.Atoi(args[3])
		if err != nil {
			log.Error("bad handoff descriptor", "arg", args[3])
			return 2
		}
		if err := resumeMain(ctx, mc, args[4:], fd, sg); err != nil {
			log.Error("holder ended", "err", err)
			return 1
		}
		return 0
	}

	var p Params
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxParams))
	if err == nil {
		err = api.DecodeLenient(data, &p)
	}
	if err != nil {
		writeReady(readyMsg{PID: os.Getpid(), Error: api.Errorf(api.CodeInternal, "reading the holder params: %v", err)})
		return 1
	}
	err = Run(ctx, Config{
		Params: p, Factory: mc.Factory, Version: mc.Version, Logger: log, Terminate: sg.terminate(), signals: sg,
		Ready: func(info proto.Info, err error) {
			msg := readyMsg{PID: os.Getpid(), Info: info}
			if err != nil {
				msg.Error = api.AsError(err)
			}
			writeReady(msg)
		},
	})
	if err != nil && ctx.Err() == nil {
		log.Error("holder ended", "err", err)
		return 1
	}
	return 0
}

// writeReady reports to Spawn, then points stdout at the null device so no later write reaches the pipe or a
// descriptor that reuses its number.
func writeReady(m readyMsg) {
	b, _ := api.Encode(m)
	os.Stdout.Write(append(b, '\n'))
	detachStdout()
}

func mainCheck(mc MainConfig) int {
	data, err := io.ReadAll(os.Stdin)
	if err == nil {
		f := mc.Factory
		if f == nil {
			f = SessionFactory{}
		}
		err = checkState(context.Background(), f, data)
	}
	if err != nil {
		fmt.Fprintln(os.Stdout, "error:", err)
		return 1
	}
	fmt.Fprintln(os.Stdout, "ok")
	return 0
}

// readReady reads the ready line of a new holder.
func readReady(r io.Reader) (readyMsg, error) {
	line, err := bufio.NewReader(io.LimitReader(r, 1<<20)).ReadString('\n')
	if err != nil {
		return readyMsg{}, fmt.Errorf("holder: no ready report: %w", err)
	}
	var m readyMsg
	if err := api.DecodeLenient([]byte(line), &m); err != nil {
		return readyMsg{}, fmt.Errorf("holder: bad ready report %q: %w", strings.TrimSpace(line), err)
	}
	return m, nil
}
