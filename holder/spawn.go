package holder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/holder/proto"
)

// SpawnConfig configures Spawn.
type SpawnConfig struct {
	Params
	// Executable is the binary to run as the holder; empty means the current executable. A host may name a small
	// helper binary instead of itself.
	Executable string
	// Env is the holder's environment; nil means SanitizeEnv(os.Environ()). The program's environment is set by
	// Params.Settings.Env, not by this.
	Env []string
	// Stderr receives the holder's logs; nil discards them.
	Stderr *os.File
	Logger *slog.Logger
}

// Spawned describes a holder that Spawn started.
type Spawned struct {
	// PID is the holder's process id.
	PID int
	// Info is the holder's description at start.
	Info proto.Info
}

// Spawn starts a holder for a new session, detached from the caller so that it survives the caller's end: in a new
// session on Linux and macOS, and on Windows outside the caller's job (CREATE_BREAKAWAY_FROM_JOB; Spawn fails with
// an error matching pty.ErrBreakawayDenied when the job forbids it) and without a console. The holder runs with a
// sanitized environment and receives its params through a pipe, never through its arguments.
//
// Spawn returns once the holder published its endpoint and the session's program runs, or with the error that
// stopped the start (an *api.Error from the session, such as a program that does not exist). Canceling ctx while
// Spawn waits kills the holder. Connect to the holder afterwards with Rendezvous.Connect.
func Spawn(ctx context.Context, sc SpawnConfig) (Spawned, error) {
	if err := checkID(sc.ID); err != nil {
		return Spawned{}, err
	}
	if sc.Dir == "" {
		return Spawned{}, errors.New("holder: Params.Dir is empty")
	}
	if err := (Rendezvous{Dir: sc.Dir}).Prepare(); err != nil {
		return Spawned{}, err
	}
	exe := sc.Executable
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return Spawned{}, fmt.Errorf("holder: finding the executable: %w", err)
		}
	}
	if err := spawnCheck(); err != nil {
		return Spawned{}, err
	}
	params, err := api.Encode(sc.Params)
	if err != nil {
		return Spawned{}, err
	}
	env := sc.Env
	if env == nil {
		env = SanitizeEnv(os.Environ())
	}
	stdin, w, err := os.Pipe()
	if err != nil {
		return Spawned{}, err
	}
	r, stdout, err := os.Pipe()
	if err != nil {
		stdin.Close()
		w.Close()
		return Spawned{}, err
	}
	defer r.Close()
	cmd := exec.Command(exe, HolderArg, modeRun)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout = stdin, stdout
	if sc.Stderr != nil {
		cmd.Stderr = sc.Stderr
	}
	cmd.SysProcAttr = spawnAttr()
	err = cmd.Start()
	stdin.Close()
	stdout.Close()
	if err != nil {
		w.Close()
		return Spawned{}, spawnError(err)
	}
	// Reap the holder if the caller outlives it.
	go cmd.Wait()

	go func() {
		w.Write(params)
		w.Close()
	}()
	type result struct {
		m   readyMsg
		err error
	}
	done := make(chan result, 1)
	go func() {
		m, err := readReady(r)
		done <- result{m, err}
	}()
	select {
	case <-ctx.Done():
		cmd.Process.Kill()
		r.Close()
		return Spawned{}, ctx.Err()
	case res := <-done:
		if res.err != nil {
			cmd.Process.Kill()
			return Spawned{}, res.err
		}
		if res.m.Error != nil {
			return Spawned{}, res.m.Error
		}
		return Spawned{PID: cmd.Process.Pid, Info: res.m.Info}, nil
	}
}

// SanitizeEnv keeps the variables a holder process needs and drops the rest, including every credential: PATH,
// HOME, USER, LOGNAME, SHELL, LANG, LANGUAGE, the LC_ variables, TZ, TMPDIR, and on Windows the system variables
// processes need to start. It keeps at least what a session program's default environment takes from its server.
func SanitizeEnv(env []string) []string {
	keep := []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "TZ", "TMPDIR"}
	if runtime.GOOS == "windows" {
		keep = append(keep, "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "TEMP", "TMP", "USERPROFILE",
			"USERNAME", "USERDOMAIN", "LOCALAPPDATA", "APPDATA", "PROGRAMDATA", "PROGRAMFILES", "PROGRAMFILES(X86)",
			"COMMONPROGRAMFILES", "HOMEDRIVE", "HOMEPATH", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS")
	}
	var out []string
	for _, kv := range env {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if runtime.GOOS == "windows" {
			k = strings.ToUpper(k)
		}
		if strings.HasPrefix(k, "LC_") {
			out = append(out, kv)
			continue
		}
		for _, w := range keep {
			if k == w {
				out = append(out, kv)
				break
			}
		}
	}
	return out
}
