package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
)

// targetNames lists the targets in the order -target all runs them.
var targetNames = []string{"linux", "windows", "macos"}

// target is a machine the tests run on.
type target struct {
	name     string
	goos     string
	goarch   string
	host     string   // SSH destination
	sshOpts  []string // options for ssh, without the destination
	scpOpts  []string // options for scp, without the destination
	windows  bool     // the remote shell is PowerShell
	parallel int      // default number of test binaries run at once
	jump     string   // the Linux host, which reaches the VMs and starts and stops the macOS VM
	vmCmd    string   // with a VM this tool may start and stop: the command on the jump host (~/ means its home)
}

// missing is the error for a setting a target needs.
func missing(key string) error {
	return fmt.Errorf("set %s in .env or the environment (see tools/remotetest/README.md)", key)
}

// target returns the named target with the hosts from the settings.
func (s settings) target(name string) (target, error) {
	if !slices.Contains(targetNames, name) {
		return target{}, fmt.Errorf("unknown target %q (want linux, windows, macos, or all)", name)
	}
	if s.linux == "" {
		return target{}, missing("WISP_TEST_LINUX")
	}
	// vmOpts reaches a VM through the Linux host, whose loopback interface its SSH port is forwarded to.
	vmOpts := func(dest, knownHosts string) (host string, sshOpts, scpOpts []string) {
		host, port := splitPort(dest)
		sshOpts, scpOpts = []string{"-J", s.linux}, []string{"-J", s.linux}
		if port != "" {
			sshOpts, scpOpts = append(sshOpts, "-p", port), append(scpOpts, "-P", port)
		}
		if knownHosts != "" {
			sshOpts = append(sshOpts, "-o", "UserKnownHostsFile="+knownHosts)
			scpOpts = append(scpOpts, "-o", "UserKnownHostsFile="+knownHosts)
		}
		return host, sshOpts, scpOpts
	}
	switch name {
	case "linux":
		host, port := splitPort(s.linux)
		t := target{name: name, goos: "linux", goarch: "amd64", host: host, parallel: 16, jump: s.linux}
		if port != "" {
			t.sshOpts, t.scpOpts = []string{"-p", port}, []string{"-P", port}
		}
		return t, nil
	case "windows":
		if s.windows == "" {
			return target{}, missing("WISP_TEST_WINDOWS")
		}
		host, sshOpts, scpOpts := vmOpts(s.windows, s.windowsKnownHosts)
		return target{name: name, goos: "windows", goarch: "amd64", host: host, sshOpts: sshOpts, scpOpts: scpOpts,
			windows: true, parallel: 4, jump: s.linux}, nil
	case "macos":
		if s.macos == "" {
			return target{}, missing("WISP_TEST_MACOS")
		}
		host, sshOpts, scpOpts := vmOpts(s.macos, s.macosKnownHosts)
		t := target{name: name, goos: "darwin", goarch: "amd64", host: host, sshOpts: sshOpts, scpOpts: scpOpts,
			parallel: 4, jump: s.linux}
		if s.macosVM != "" {
			t.vmCmd = s.macosVM
		}
		return t, nil
	}
	return target{}, fmt.Errorf("unknown target %q (want linux, windows, macos, or all)", name)
}

// remote runs commands on a target over one multiplexed SSH connection.
type remote struct {
	t       target
	control string // ControlPath of the master connection
	log     io.Writer
}

func newRemote(t target, controlDir string, log io.Writer) *remote {
	return &remote{t: t, control: filepath.Join(controlDir, t.name), log: log}
}

func (r *remote) commonOpts() []string {
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=4",
		"-o", "ControlPath=" + r.control,
	}
}

func (r *remote) sshArgs(extra ...string) []string {
	args := append(r.commonOpts(), "-o", "ControlMaster=auto")
	args = append(args, r.t.sshOpts...)
	args = append(args, extra...)
	return append(args, r.t.host)
}

// connect opens the master connection that later commands reuse. It lingers for ten idle minutes at most if close is
// never called.
func (r *remote) connect(ctx context.Context) error {
	logf, err := os.CreateTemp(filepath.Dir(r.control), "master-*.log")
	if err != nil {
		return err
	}
	defer os.Remove(logf.Name())
	defer logf.Close()
	args := append(r.commonOpts(), "-o", "ControlMaster=yes", "-o", "ControlPersist=600")
	args = append(args, r.t.sshOpts...)
	args = append(args, r.t.host, "exit")
	cmd := exec.CommandContext(ctx, "ssh", args...)
	// The backgrounded master inherits these descriptors; files instead of pipes keep Wait from blocking on it.
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Run(); err != nil {
		data, _ := os.ReadFile(logf.Name())
		return fmt.Errorf("ssh %s: %v\n%s", r.t.name, err, bytes.TrimSpace(data))
	}
	return nil
}

// close ends the master connection.
func (r *remote) close() {
	args := append(r.commonOpts(), r.t.sshOpts...)
	args = append(args, "-O", "exit", r.t.host)
	cmd := exec.Command("ssh", args...)
	_ = cmd.Run()
}

// script turns a shell script for the target into the single command string ssh sends. PowerShell scripts are passed
// base64-encoded, which keeps quotes and special characters away from the Windows command line.
func (r *remote) script(s string) string {
	if !r.t.windows {
		return s
	}
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	return "powershell -NoLogo -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(b)
}

// output runs a script and returns its standard output.
func (r *remote) output(ctx context.Context, script string) (string, error) {
	cmd := exec.CommandContext(ctx, "ssh", append(r.sshArgs(), r.script(script))...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("on %s: %v\n%s%s", r.t.name, err, stdout.String(), stderr.String())
	}
	return stdout.String(), nil
}

// upload copies a local file to an absolute remote path.
func (r *remote) upload(ctx context.Context, local, remotePath string) error {
	if r.t.windows {
		// Windows OpenSSH's SFTP server spells drive paths as /C:/...
		remotePath = "/" + strings.ReplaceAll(remotePath, `\`, "/")
	}
	args := append(r.commonOpts(), "-o", "ControlMaster=auto", "-q")
	args = append(args, r.t.scpOpts...)
	args = append(args, local, r.t.host+":"+remotePath)
	cmd := exec.CommandContext(ctx, "scp", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("scp to %s: %v\n%s", r.t.name, err, out)
	}
	return nil
}

// layout is where a run lives on the remote machine.
type layout struct {
	base string // per-user test directory shared by runs
	dir  string // this run's directory
	sep  string
}

func (l layout) join(elem ...string) string {
	return strings.Join(append([]string{l.dir}, elem...), l.sep)
}

// prepare creates the shared test directory and returns this run's layout.
func (r *remote) prepare(ctx context.Context, run string) (layout, error) {
	if r.t.windows {
		out, err := r.output(ctx, windowsBaseScript)
		if err != nil {
			return layout{}, err
		}
		base := strings.TrimSpace(out)
		if base == "" {
			return layout{}, fmt.Errorf("on %s: could not resolve %%TEMP%%", r.t.name)
		}
		return layout{base: base, dir: base + `\` + run, sep: `\`}, nil
	}
	out, err := r.output(ctx, posixBaseScript)
	if err != nil {
		return layout{}, err
	}
	base := strings.TrimSpace(out)
	if !strings.HasPrefix(base, "/tmp/wisp-test-") {
		return layout{}, fmt.Errorf("on %s: unexpected test directory %q", r.t.name, base)
	}
	return layout{base: base, dir: base + "/" + run, sep: "/"}, nil
}

// leftoverAge is how old an earlier run's directory (or upload) in the shared test directory must be before a new run
// removes it: runs take minutes, so older ones are left over by crashed runs, cleanups that failed, or -keep.
const leftoverAge = 6 * time.Hour

// runGlob matches the names runID makes, with or without the upload's .tgz suffix.
const runGlob = `[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]-[0-9][0-9][0-9][0-9][0-9][0-9]-*`

// posixBaseScript creates the user's private test directory, removes earlier runs left there longer than leftoverAge,
// and prints its path. It refuses a directory that another user created first, or a symbolic link, because whoever
// controls it could swap the test binaries before they run.
var posixBaseScript = `b=/tmp/wisp-test-$(id -u); mkdir -m 700 "$b" 2>/dev/null; ` +
	`if [ -L "$b" ] || [ ! -d "$b" ] || [ ! -O "$b" ]; then echo "$b is not a directory owned by $(id -un)" >&2; exit 1; fi; ` +
	fmt.Sprintf(`find "$b" -mindepth 1 -maxdepth 1 -name '%s' -mmin +%d -exec rm -rf {} + 2>/dev/null; `,
		runGlob, int(leftoverAge.Minutes())) +
	`chmod 700 "$b" && echo "$b"`

// windowsBaseScript creates the test directory under %TEMP%, removes earlier runs left there longer than leftoverAge
// after it ended the processes still running from them, and prints its path.
var windowsBaseScript = `$b = Join-Path $env:TEMP 'wisp-test'; New-Item -ItemType Directory -Force -Path $b | Out-Null; ` +
	fmt.Sprintf(`Get-ChildItem -LiteralPath $b -Force | Where-Object { $_.Name -like '%s' -and $_.LastWriteTime -lt (Get-Date).AddHours(-%d) } | `,
		runGlob, int(leftoverAge.Hours())) +
	`ForEach-Object { $f = $_.FullName; $o = $f + '\'; ` +
	`Get-Process | Where-Object { $_.Path -and $_.Path.StartsWith($o, [StringComparison]::OrdinalIgnoreCase) } | Stop-Process -Force -ErrorAction SilentlyContinue; ` +
	`Remove-Item -Recurse -Force -LiteralPath $f -ErrorAction SilentlyContinue }; (Get-Item -LiteralPath $b).FullName`

// unpack extracts the uploaded tarball into the run directory and deletes it.
func (r *remote) unpack(ctx context.Context, l layout, tarball string) error {
	var s string
	if r.t.windows {
		s = fmt.Sprintf(`$ErrorActionPreference = 'Stop'; New-Item -ItemType Directory -Force -Path %[1]s | Out-Null; tar.exe -xzf %[2]s -C %[1]s; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; Remove-Item -LiteralPath %[2]s`,
			psQuote(l.dir), psQuote(tarball))
	} else {
		s = fmt.Sprintf("mkdir -p %[1]s && tar -xzf %[2]s -C %[1]s && rm -f %[2]s", shQuote(l.dir), shQuote(tarball))
	}
	_, err := r.output(ctx, s)
	return err
}

// agentCommand runs the agent in the run directory.
func (r *remote) agentCommand(l layout, agent string) string {
	if r.t.windows {
		return r.script(fmt.Sprintf(`Set-Location -LiteralPath %s; & %s agent -manifest %s; exit $LASTEXITCODE`,
			psQuote(l.dir), psQuote(l.join(agent)), manifestFile))
	}
	return fmt.Sprintf("cd %s && exec ./%s agent -manifest %s -watch-stdin", shQuote(l.dir), agent, manifestFile)
}

// remove deletes the run directory. On Windows a test binary cannot be deleted while a process it started (a detached
// manager or holder ending after its test) still runs from it, so removal is tried again for a while, and what stayed
// is listed when it gives up.
func (r *remote) remove(ctx context.Context, l layout) error {
	var s string
	if r.t.windows {
		s = fmt.Sprintf(`$d = %s; $until = (Get-Date).AddSeconds(45); while ($true) { `+
			`Remove-Item -Recurse -Force -LiteralPath $d -ErrorAction SilentlyContinue; `+
			`if (-not (Test-Path -LiteralPath $d)) { exit 0 }; `+
			`if ((Get-Date) -gt $until) { Get-ChildItem -LiteralPath $d -Recurse -Force | ForEach-Object { [Console]::Error.WriteLine('left: ' + $_.FullName) }; exit 1 }; `+
			`Start-Sleep -Milliseconds 500 }`, psQuote(l.dir))
	} else {
		s = "rm -rf " + shQuote(l.dir)
	}
	_, err := r.output(ctx, s)
	return err
}

// reachable reports whether the target answers over SSH right now.
func (r *remote) reachable(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := append(r.commonOpts(), "-o", "ControlMaster=no", "-o", "ConnectTimeout=5")
	args = append(args, r.t.sshOpts...)
	args = append(args, r.t.host, r.script("exit 0"))
	return exec.CommandContext(ctx, "ssh", args...).Run() == nil
}

// vmDir is the directory on the jump host where runs record their use of the macOS VM: one file per run using it, and
// .started while a run of this tool started it and nobody asked to keep it. Both scripts below hold .lock while they
// look and act, so one run never stops the VM between another run's arrival and its first SSH connection. flock -o keeps
// the lock away from the VM process that the VM command's start leaves running; records older than twelve hours count
// as left over by crashed runs.
const vmDir = "$HOME/.cache/wisp-remotetest-vm"

// vmCmdPrelude sets c to the VM command, the inner script's argument N, with a leading ~/ resolved against $HOME. The
// command travels as an argument, never inside the script text, so no character in it needs quoting there.
func vmCmdPrelude(n int) string {
	return fmt.Sprintf(`c=$%d; case $c in "~/"*) c=$HOME/${c#"~/"};; esac; `, n)
}

// vmAcquireScript records run as a user of the VM and starts the VM with vmCmd if it is stopped, printing "started"
// then.
func vmAcquireScript(vmCmd, run string) string {
	return `d="` + vmDir + `"; mkdir -p "$d" && exec flock -o -w 600 "$d/.lock" sh -c '` + vmCmdPrelude(3) +
		`find "$1" -maxdepth 1 -type f -name "[0-9]*" -mmin +720 -exec rm -f {} +; ` +
		`touch "$1/$2" || exit 1; ` +
		`st=$("$c" status) || exit 1; ` +
		`if printf "%s\n" "$st" | grep -q "^state: *stopped"; then "$c" start --bg >&2 && touch "$1/.started" && echo started; fi` +
		`' sh "$d" ` + shQuote(run) + " " + shQuote(vmCmd)
}

// vmReleaseScript removes run's record. When this tool started the VM and no other run used it in the last twelve
// hours, it stops the VM and prints "stopped"; when others still use it, it prints "busy". With keep, the VM stays up
// and later runs leave it running too.
func vmReleaseScript(vmCmd, run string, keep bool) string {
	mode := "stop"
	if keep {
		mode = "keep"
	}
	return `d="` + vmDir + `"; mkdir -p "$d" && exec flock -o -w 600 "$d/.lock" sh -c '` + vmCmdPrelude(4) +
		`rm -f "$1/$2"; ` +
		`if [ "$3" = keep ]; then rm -f "$1/.started"; exit 0; fi; ` +
		`[ -f "$1/.started" ] || exit 0; ` +
		`if [ -n "$(find "$1" -maxdepth 1 -type f -name "[0-9]*" -mmin -720)" ]; then echo busy; exit 0; fi; ` +
		`"$c" stop >&2 && rm -f "$1/.started" && echo stopped` +
		`' sh "$d" ` + shQuote(run) + " " + mode + " " + shQuote(vmCmd)
}

// onJumpHost runs a shell script on the jump host and returns its standard output.
func onJumpHost(ctx context.Context, jumpHost, script string) (string, error) {
	host, port := splitPort(jumpHost)
	args := []string{"-o", "BatchMode=yes"}
	if port != "" {
		args = append(args, "-p", port)
	}
	cmd := exec.CommandContext(ctx, "ssh", append(args, host, script)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("on %s: %v\n%s", jumpHost, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// acquireVM registers run as a user of the VM, starts the VM if needed, and waits until it answers over SSH. Call
// releaseVM afterwards even when acquireVM fails.
func (r *remote) acquireVM(ctx context.Context, run string, bootTimeout time.Duration) error {
	actx, cancel := context.WithTimeout(ctx, 11*time.Minute)
	defer cancel()
	out, err := onJumpHost(actx, r.t.jump, vmAcquireScript(r.t.vmCmd, run))
	if err != nil {
		return fmt.Errorf("starting the VM: %w", err)
	}
	if out == "started" {
		fmt.Fprintf(r.log, "%s: started the VM on %s\n", r.t.name, r.t.jump)
	}
	if r.reachable(ctx) {
		return nil
	}
	fmt.Fprintf(r.log, "%s: waiting up to %s for SSH\n", r.t.name, bootTimeout)
	deadline := time.Now().Add(bootTimeout)
	for !r.reachable(ctx) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: no SSH after %s", r.t.name, bootTimeout)
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	return nil
}

// releaseVM unregisters run and stops the VM if this tool started it and no other run is using it.
func (r *remote) releaseVM(ctx context.Context, run string, keep bool) {
	out, err := onJumpHost(ctx, r.t.jump, vmReleaseScript(r.t.vmCmd, run, keep))
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "remotetest: releasing the VM: %v\n", err)
	case out == "stopped":
		fmt.Fprintf(r.log, "%s: stopped the VM\n", r.t.name)
	case out == "busy":
		fmt.Fprintf(r.log, "%s: leaving the VM running for other runs\n", r.t.name)
	}
}

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// psQuote quotes s as a PowerShell literal string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
