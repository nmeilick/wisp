# End-to-end tests

This package drives the real `wisp` binary the way a person or script would: start it, run commands, wait for screen
conditions, and check the output. Feature packages add their tests here as `*_test.go` files in package `e2e`.

## Running

```sh
make e2e                       # local: builds bin/wisp, then runs go test ./test/...
make e2e RUN=TestWait          # only matching tests
go run ./tools/remotetest -target linux -pkg ./test/...   # on another machine, see tools/remotetest/README.md
```

Without a wisp binary every test skips with a message saying so. The harness looks for the binary in this order:

1. `$WISP_E2E_BIN`, a path to a built binary. The remote test runner builds `cmd/wisp` for the target and sets it.
2. Otherwise, inside the repository, it builds `cmd/wisp` once per test process into `bin/e2e/wisp`.

Upgrade tests also need a second build of the same code that reports version `e2e-next`: `NextWisp(t)` returns
`$WISP_E2E_BIN_NEXT`, which the remote runner builds and sets, or builds it into `bin/e2e/wisp-next` inside the repository.

Set `WISP_E2E_KEEP=1` to keep the directory of a failed test's environment for inspection.

## Writing a test

```go
func TestRunAndView(t *testing.T) {
	env := e2e.NewEnv(t) // skips if there is no wisp binary
	if r := env.Run("run", "--name", "s1", "--", "sh"); r.Code != 0 {
		t.Fatal(r)
	}
	env.WaitFor(5*time.Second, e2e.StdoutContains("$ "), "view", "s1")
}
```

What the harness gives you:

- `NewEnv(t)` creates a fresh environment with its own `HOME`, XDG config, state, data, cache, and runtime directories,
  and its own temporary directory (on Windows also `USERPROFILE`, `APPDATA`, `LOCALAPPDATA`, `TEMP`, and `TMP`).
  Inherited `WISP_*` variables are dropped. Add your own with `env.Setenv`.
- `env.Run(args...)` runs wisp and returns stdout, stderr, and the exit code. A non-zero exit is a result you check; a
  command that cannot start or runs longer than `env.Timeout` (30 seconds by default) fails the test.
- `env.Command(ctx, args...)` returns an unstarted `*exec.Cmd` for standard input, long-running commands such as
  attach, or custom timing.
- `env.Poll(cond, timeout)` and `env.WaitFor(timeout, match, args...)` wait for a condition by checking repeatedly.
  Never sleep for a fixed time instead.
- `env.Install(path)` replaces the environment's binary as an update in place does, for upgrade tests.
- Cleanup kills every process whose executable is the environment's copy of wisp (daemons and holders included),
  fails the test if one survives, then deletes the directory. `env.Processes()` and `env.KillAll()` are there for tests about process lifetime.

## Rules

- One focused test per behavior; keep each test independent, with its own `NewEnv`.
- Unix socket paths are short (about 104 bytes on macOS). Environments live under `/tmp` on macOS for that reason;
  keep the names you add inside them short.
- Tests run on Linux, macOS, and Windows. Guard platform-only behavior with `runtime.GOOS` checks and `t.Skip`, and
  say why in the skip message.
