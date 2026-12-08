package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/internal/testproc"
)

// manifestFile is the name of the run description inside the uploaded directory.
const manifestFile = "manifest.json"

// wispBinEnv names the variable that points end-to-end tests at a prebuilt wisp binary, and wispNextEnv the one that
// points them at a second build with another version, the target of upgrade tests.
const (
	wispBinEnv  = "WISP_E2E_BIN"
	wispNextEnv = "WISP_E2E_BIN_NEXT"
)

// maxOutput bounds the output kept per package; the tail is kept because failures are reported last.
const maxOutput = 4 << 20

// maxLine bounds one encoded result line. JSON escaping turns a control byte or an invalid UTF-8 byte into six bytes,
// the most any input byte grows, so a full output plus the agent's own notes always fits.
const maxLine = 6*maxOutput + 1<<20

// manifest describes one run for the agent. Paths are slash-separated and relative to the manifest's directory.
type manifest struct {
	Packages   []manifestPkg `json:"packages"`
	WispBinary string        `json:"wispBinary,omitempty"`
	WispNext   string        `json:"wispNext,omitempty"`
	Run        string        `json:"run,omitempty"`
	Timeout    string        `json:"timeout"`
	Parallel   int           `json:"parallel"`
	Short      bool          `json:"short,omitempty"`
	Count      int           `json:"count,omitempty"`
}

// manifestPkg is one test binary to run.
type manifestPkg struct {
	ImportPath string `json:"importPath"`
	Dir        string `json:"dir"`
	Binary     string `json:"binary"`
	NeedsWisp  bool   `json:"needsWisp,omitempty"`
}

// Package statuses. The agent reports pass, fail, skip, and nomatch; the runner adds the others.
const (
	statusPass      = "pass"
	statusFail      = "fail"
	statusSkip      = "skip"    // every test skipped
	statusNoMatch   = "nomatch" // -run matched no test
	statusCached    = "cached"  // unchanged since its last pass
	statusBuildFail = "build"   // the test binary did not compile
)

// result is the outcome of one package, sent by the agent as one JSON line.
type result struct {
	Package string  `json:"package"`
	Status  string  `json:"status"`
	Elapsed float64 `json:"elapsed"`
	Output  string  `json:"output,omitempty"`
}

func failed(status string) bool { return status == statusFail || status == statusBuildFail }

func agentMain(args []string) int {
	fs := flag.NewFlagSet("remotetest agent", flag.ContinueOnError)
	manifestPath := fs.String("manifest", manifestFile, "run description written by the runner")
	watchStdin := fs.Bool("watch-stdin", false, "stop all tests when standard input closes (the SSH session ended)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	m, err := readManifest(*manifestPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest agent:", err)
		return 2
	}
	timeout, err := time.ParseDuration(m.Timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest agent: bad timeout:", err)
		return 2
	}

	started := time.Now()
	// Console hosts of earlier runs whose agent ended before it could end them (a dropped SSH session) would keep
	// their run directories from the sweep (leftoverAge) for good.
	if ended := reapOrphanConsoles(time.Time{}, started.Add(-leftoverAge)); len(ended) > 0 {
		fmt.Printf("remotetest agent: ended %d console hosts (conhost.exe) left by earlier runs: %s\n", len(ended),
			strings.Join(ended, " "))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if *watchStdin {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			cancel()
		}()
	}

	base, err := filepath.Abs(filepath.Dir(*manifestPath))
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest agent:", err)
		return 2
	}
	wisp := ""
	if m.WispBinary != "" {
		wisp = filepath.Join(base, filepath.FromSlash(m.WispBinary))
	}

	results := make(chan result)
	jobs := make(chan manifestPkg)
	var wg sync.WaitGroup
	for range max(1, m.Parallel) {
		wg.Go(func() {
			for p := range jobs {
				results <- runTestBinary(ctx, base, p, m, wisp, timeout)
			}
		})
	}
	go func() {
		for _, p := range m.Packages {
			jobs <- p
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	code := 0
	for r := range results {
		if failed(r.Status) {
			code = 1
		}
		line, err := encodeResult(r)
		if err != nil {
			fmt.Fprintln(os.Stderr, "remotetest agent:", err)
			code = 1
			continue
		}
		_, _ = os.Stdout.Write(append(line, '\n'))
	}
	// The runner prints lines that are not results as they are.
	if ended := reapOrphanConsoles(started, time.Now()); len(ended) > 0 {
		fmt.Printf("remotetest agent: ended %d console hosts (conhost.exe) whose holder had gone: %s\n", len(ended),
			strings.Join(ended, " "))
	}
	return code
}

func readManifest(path string) (*manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &m, nil
}

// runTestBinary runs one package's test binary in its own directory, so relative testdata paths resolve as under go test.
func runTestBinary(ctx context.Context, base string, p manifestPkg, m *manifest, wisp string, timeout time.Duration) result {
	dir := filepath.Join(base, filepath.FromSlash(p.Dir))
	args := []string{"-test.v", "-test.timeout=" + timeout.String()}
	if m.Run != "" {
		args = append(args, "-test.run="+m.Run)
	}
	if m.Short {
		args = append(args, "-test.short")
	}
	if m.Count > 1 {
		args = append(args, fmt.Sprintf("-test.count=%d", m.Count))
	}
	// The test binary panics with a goroutine dump at -test.timeout; the extra minute only catches binaries that hang
	// beyond that.
	ctx, cancel := context.WithTimeout(ctx, timeout+time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, p.Binary), args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	if p.NeedsWisp && wisp != "" {
		cmd.Env = append(cmd.Env, wispBinEnv+"="+wisp)
		if m.WispNext != "" {
			cmd.Env = append(cmd.Env, wispNextEnv+"="+filepath.Join(base, filepath.FromSlash(m.WispNext)))
		}
	}
	out := &tailBuffer{max: maxOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	// Leftover grandchildren holding the output pipe must not stall the result.
	cmd.WaitDelay = 10 * time.Second

	start := time.Now()
	err := cmd.Run()
	r := result{Package: p.ImportPath, Elapsed: time.Since(start).Seconds(), Output: out.String()}
	// Holders and managers that tests start re-run the test binary; any still running now were left behind.
	left, survived := testproc.Reap(2*time.Second, cmd.Path)
	if len(left) > 0 {
		r.Output += fmt.Sprintf("\nremotetest agent: the tests left %d processes running from %s; killed: %v\n", len(left), cmd.Path, left)
		if len(survived) > 0 {
			r.Output += fmt.Sprintf("remotetest agent: still running after SIGKILL: %v\n", survived)
		}
	}
	switch {
	case err != nil:
		r.Status = statusFail
		if ctx.Err() != nil {
			r.Output += fmt.Sprintf("\nremotetest agent: killed: %v\n", ctx.Err())
		} else if _, ok := err.(*exec.ExitError); !ok {
			r.Output += fmt.Sprintf("\nremotetest agent: %v\n", err)
		}
	case len(left) > 0:
		r.Status = statusFail
	default:
		r.Status = classifyPass(r.Output)
	}
	return r
}

// classifyPass refines a successful exit from verbose test output.
func classifyPass(out string) string {
	if strings.Contains(out, "testing: warning: no tests to run") {
		return statusNoMatch
	}
	if strings.Contains(out, "--- SKIP") && !strings.Contains(out, "--- PASS") {
		return statusSkip
	}
	return statusPass
}

// encodeResult encodes r as one line of at most maxLine bytes, dropping all but the end of its output if it would not
// fit.
func encodeResult(r result) ([]byte, error) {
	line, err := marshalASCII(r)
	if err != nil || len(line) <= maxLine {
		return line, err
	}
	r.Output = "[output too large to send; only its end follows]\n" + r.Output[len(r.Output)-maxLine/16:]
	return marshalASCII(r)
}

// marshalASCII encodes v as JSON with every non-ASCII rune escaped, so the line survives code-page conversion by a
// Windows shell in between.
func marshalASCII(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if !bytes.ContainsFunc(data, func(r rune) bool { return r >= utf8.RuneSelf }) {
		return data, nil
	}
	b := make([]byte, 0, len(data)+len(data)/2)
	for _, r := range string(data) {
		switch {
		case r < utf8.RuneSelf:
			b = append(b, byte(r))
		case r > 0xFFFF:
			r -= 0x10000
			b = appendEscape(appendEscape(b, 0xD800+(r>>10)), 0xDC00+(r&0x3FF))
		default:
			b = appendEscape(b, r)
		}
	}
	return b, nil
}

// appendEscape appends the JSON escape \uXXXX for a rune in the Basic Multilingual Plane.
func appendEscape(b []byte, r rune) []byte {
	const hex = "0123456789abcdef"
	return append(b, '\\', 'u', hex[r>>12&0xF], hex[r>>8&0xF], hex[r>>4&0xF], hex[r&0xF])
}

// tailBuffer keeps the last max bytes written to it. It grows up to max and then overwrites its oldest bytes in place,
// so a test that prints far more than max costs no more than copying each byte once.
type tailBuffer struct {
	mu        sync.Mutex
	buf       []byte
	pos       int // next byte to overwrite once buf is full
	max       int
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if k := min(len(p), t.max-len(t.buf)); k > 0 {
		t.buf = append(t.buf, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		t.truncated = true
		if len(p) > t.max {
			p = p[len(p)-t.max:]
		}
		for len(p) > 0 {
			k := copy(t.buf[t.pos:], p)
			t.pos = (t.pos + k) % t.max
			p = p[k:]
		}
	}
	return n, nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.truncated {
		return string(t.buf)
	}
	return "[output truncated to its last part]\n" + string(t.buf[t.pos:]) + string(t.buf[:t.pos])
}
