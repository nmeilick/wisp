# remotetest

remotetest runs the repository's tests on other machines: a Linux host, and Windows and macOS VMs that the Linux host
reaches. Use it for tests that need a real PTY, real processes, or another operating system. For each target it
cross-compiles the test binaries of every module locally, uploads them with their `testdata` directories to a fresh run
directory, and runs them there in parallel. It prints each package's result as it finishes, with the full output of
failures, then a summary table. It exits non-zero if anything failed or did not compile. A `-run` filter that matches no
test also counts as a failure, since it is almost always a typo.

```sh
go run ./tools/remotetest -target linux -pkg ./pty -run TestHangup
go run ./tools/remotetest -target windows -pkg ./pty,./session/...
go run ./tools/remotetest -target all -force
```

`go run ./tools/remotetest -h` lists every flag.

## Hosts

The hosts come from environment variables. Variables the environment leaves unset are read from `.env` at the
repository root, which git ignores. A target needs only its own variables, plus `WISP_TEST_LINUX` for the VMs.

| Variable | Meaning |
| --- | --- |
| `WISP_TEST_LINUX` | SSH destination of the Linux target (`user@host[:port]`). The VMs are reached through it. For an IPv6 address, use an alias from your `ssh_config`. |
| `WISP_TEST_WINDOWS` | SSH destination of the Windows VM as the Linux host sees it, such as `user@127.0.0.1:2222`. |
| `WISP_TEST_WINDOWS_KNOWN_HOSTS` | Optional known_hosts file for the Windows VM. |
| `WISP_TEST_MACOS` | SSH destination of the macOS VM as the Linux host sees it, such as `user@127.0.0.1:2223`. |
| `WISP_TEST_MACOS_KNOWN_HOSTS` | Optional known_hosts file for the macOS VM. |
| `WISP_TEST_MACOS_VM` | Optional command on the Linux host that takes `status`, `start --bg`, and `stop` for the macOS VM. `status` prints a line `state: stopped` while the VM is off. Without it, the VM must already run. |

An example `.env`:

```sh
WISP_TEST_LINUX=me@testbox
WISP_TEST_WINDOWS=tester@127.0.0.1:2222
WISP_TEST_WINDOWS_KNOWN_HOSTS=~/.ssh/known_hosts_winvm
WISP_TEST_MACOS=me@127.0.0.1:2223
WISP_TEST_MACOS_VM=~/bin/macvm
```

SSH must work without a password prompt (keys or an agent). A git-ignored `Makefile.local` at the repository root is
included by the Makefile, so you can wrap these commands in your own make targets there.

## Common flags

| Flag | Meaning |
| --- | --- |
| `-target` | `linux`, `windows`, `macos`, or `all`; a comma-separated list runs each in turn. |
| `-pkg ./term,./vt/...` | Package directories relative to the repository root; `/...` includes subdirectories. |
| `-run regexp` | Passed to `-test.run`. |
| `-parallel n` | Test binaries run at once on the target (16 on Linux, 4 on the VMs). |
| `-keep` | Keep the remote run directory when something fails; later runs remove it after six hours. |
| `-force` | Run packages even if they passed unchanged before. |
| `-v` | Print the output of passing packages too. |
| `-count n` | Run each test that many times, to shake out flaky tests. |
| `-build-on user@host` | Compile on that host instead of locally. The repository, without `.git`, `bin/`, `node_modules`, test binaries, `.env`, and `Makefile.local`, is synced to `/tmp/wisp-go/src/<dir>` there, and the binaries are built with the local Go version and copied back. |
| `-keep-vm` | Leave the macOS VM running after this run, and let later runs leave it running too. |

## How runs behave

**Skipping unchanged packages.** The runner remembers, per target, a key for each package's last pass: a hash of its
test binary and `testdata`, the `-run` filter, and the test flags (plus the target's wisp binary for packages under
`test/`). A package with the same key is reported as `CACHED` and not run again. When every selected package is cached,
the target is not contacted at all, so the macOS VM is not even started. The cache lives in `~/.cache/wisp-remotetest/`.
Use `-force` when a test depends on something outside its binary, such as the state of the remote machine.

**Remote run directories.** Each run gets its own directory inside a private per-user directory:
`/tmp/wisp-test-<uid>/<run>` (mode 0700) on Linux and macOS, `%TEMP%\wisp-test\<run>` on Windows. Every test binary runs
with its own package directory as the working directory, so `testdata/...` paths work as under `go test`, but files
elsewhere in the repository are not there. Packages that need the wisp binary find it through `WISP_E2E_BIN`. A run
removes its directory when it ends; on Windows it keeps trying for 45 seconds while a process that is still ending holds
a test binary. On Windows the agent first ends the console hosts (`conhost.exe`) that started during the run and whose
holder has gone, since they keep a package directory as their working directory; it also ends such orphaned console
hosts older than six hours. Each run removes earlier run directories older than six hours, after ending the processes
whose binaries lie in them.

**Processes left behind fail the run.** Holders outlive the managers that start them by design, so a test that starts
holders or managers must stop them. Packages whose tests start processes run them through `testproc.Main` from
`internal/testproc` in their `TestMain`: after the tests it kills anything still running from the test binary and fails
the package. Tests that copy the binary elsewhere call `testproc.Cleanup(t, dir)`. The runner applies the same check to
every package after its test binary exits.

**The macOS VM.** Runs share the VM: each registers itself on the Linux host before it boots or connects, and the last
run to leave stops the VM, but only if one of them started it. The registrations live in `~/.cache/wisp-remotetest-vm`
on the Linux host; one left behind by a crashed run keeps the VM up for at most twelve hours.

**Output.** The runner keeps the last 4 MiB of each package's output and says so when it cut the beginning.

## Notes for test authors

- Windows: the remote shell is Windows PowerShell 5.1. The runner sends its scripts base64-encoded and its results as
  ASCII-only JSON, so neither quoting nor code pages get in the way. Never match on system messages, which may be
  localized. An interrupted run (Ctrl-C) stops the runner, but test binaries already running on Windows continue until
  their `-test.timeout`; on Linux and macOS they are killed when the SSH session ends.
- macOS: Unix socket paths are limited to 104 bytes and `$TMPDIR` is long there; put sockets under `/tmp` or another
  short path.
