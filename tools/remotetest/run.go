package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

// maxRemoteJobs bounds the compiles at once on a build host: they share one SSH connection, and sshd allows ten
// sessions on a connection by default.
const maxRemoteJobs = 8

// nextVersion is the version of the second wisp build that end-to-end upgrade tests switch to.
const nextVersion = "e2e-next"

// agentName is the agent binary's file name in the run directory, without the Windows extension.
const agentName = "remotetest-agent"

// config holds the command-line settings of one invocation.
type config struct {
	root        string
	modulePath  string
	targets     []string
	filter      pkgFilter
	run         string
	short       bool
	count       int
	parallel    int
	jobs        int
	buildOn     string
	timeout     time.Duration
	bootTimeout time.Duration
	keep        bool
	keepVM      bool
	force       bool
	verbose     bool
	out         io.Writer
}

func runMain(args []string) int {
	fs := flag.NewFlagSet("remotetest", flag.ContinueOnError)
	targetSpec := fs.String("target", "linux", "where to run: linux, windows, macos, or all; a comma-separated list runs each in turn")
	pkgSpec := fs.String("pkg", "", "comma-separated package directories relative to the repository root, such as ./term or ./vt/...; empty means every package with tests")
	run := fs.String("run", "", "run only tests matching this regular expression (passed to -test.run)")
	short := fs.Bool("short", false, "pass -test.short")
	count := fs.Int("count", 1, "run each test N times (passed to -test.count), to shake out flaky tests")
	parallel := fs.Int("parallel", 0, "test binaries run at once on the target (default: 16 on linux, 4 on the VMs)")
	jobs := fs.Int("j", 0, "test binaries compiled at once (default: 2 locally; 8, also at most, with -build-on)")
	buildOn := fs.String("build-on", "", "compile on this SSH host, such as user@buildhost, instead of locally: the repository is synced to "+buildBase+"/src there")
	timeout := fs.Duration("timeout", 10*time.Minute, "per test binary, passed to -test.timeout")
	bootTimeout := fs.Duration("boot-timeout", 5*time.Minute, "how long to wait for a VM to answer over SSH after starting it")
	keep := fs.Bool("keep", false, "keep the remote run directory when a package fails (later runs remove it after six hours)")
	keepVM := fs.Bool("keep-vm", false, "leave the VM running after this run, and let later runs leave it running too")
	force := fs.Bool("force", false, "run packages even if they passed unchanged before")
	verbose := fs.Bool("v", false, "print the output of passing packages too")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "remotetest: unexpected arguments %q\n", fs.Args())
		return 2
	}

	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest:", err)
		return 2
	}
	root, err := findRoot(wd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest:", err)
		return 2
	}
	cfg := config{
		root: root, modulePath: rootModulePath(root),
		run: *run, short: *short, count: *count, parallel: *parallel, jobs: *jobs, buildOn: *buildOn, timeout: *timeout, bootTimeout: *bootTimeout,
		keep: *keep, keepVM: *keepVM, force: *force, verbose: *verbose, out: os.Stdout,
	}
	cfg.filter = newPkgFilter(*pkgSpec, cfg.modulePath)
	switch {
	case cfg.jobs <= 0 && cfg.buildOn != "":
		cfg.jobs = maxRemoteJobs
	case cfg.jobs <= 0:
		cfg.jobs = 2
	case cfg.buildOn != "":
		cfg.jobs = min(cfg.jobs, maxRemoteJobs)
	}
	st, err := loadSettings(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "remotetest:", err)
		return 2
	}
	all := map[string]target{}
	for name := range strings.SplitSeq(*targetSpec, ",") {
		names := []string{strings.TrimSpace(name)}
		if names[0] == "all" {
			names = targetNames
		}
		for _, name := range names {
			t, err := st.target(name)
			if err != nil {
				fmt.Fprintf(os.Stderr, "remotetest: %s: %v\n", name, err)
				return 2
			}
			all[name] = t
			cfg.targets = append(cfg.targets, name)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code := 0
	var summaries []string
	for _, name := range cfg.targets {
		ok, line, err := runTarget(ctx, cfg, all[name])
		if err != nil {
			fmt.Fprintf(os.Stderr, "remotetest: %s: %v\n", name, err)
			line = fmt.Sprintf("%s: error: %v", name, firstLine(err.Error()))
			ok = false
		}
		if !ok {
			code = 1
		}
		summaries = append(summaries, line)
		if ctx.Err() != nil {
			break
		}
	}
	if len(summaries) > 1 {
		fmt.Fprintln(cfg.out, "\nall targets:")
		for _, s := range summaries {
			fmt.Fprintln(cfg.out, "  "+s)
		}
	}
	return code
}

// runTarget builds, uploads, and runs the selected tests on one target. It reports whether every package passed and a
// one-line summary.
func runTarget(ctx context.Context, cfg config, t target) (ok bool, summary string, err error) {
	start := time.Now()
	fmt.Fprintf(cfg.out, "== %s (%s/%s)\n", t.name, t.goos, t.goarch)

	modules, err := findModules(ctx, cfg.root)
	if err != nil {
		return false, "", err
	}
	all, err := listTestPackages(ctx, cfg.root, modules, t.goos, t.goarch)
	if err != nil {
		return false, "", err
	}
	var pkgs []testPackage
	for _, p := range all {
		if cfg.filter.match(p.Rel) {
			pkgs = append(pkgs, p)
		}
	}
	if len(pkgs) == 0 {
		if !cfg.filter.empty() {
			return false, "", fmt.Errorf("no package with tests matches -pkg %s", strings.Join(cfg.filter.patterns, ","))
		}
		fmt.Fprintln(cfg.out, "no packages with tests")
		return true, t.name + ": no packages with tests", nil
	}

	work, err := os.MkdirTemp("", "remotetest-")
	if err != nil {
		return false, "", err
	}
	defer os.RemoveAll(work)
	stage := filepath.Join(work, "stage")
	b := newBuilder(cfg.root, stage, t.goos, t.goarch)
	if cfg.buildOn != "" {
		fmt.Fprintf(cfg.out, "syncing the repository to %s\n", cfg.buildOn)
		h, err := newBuildHost(ctx, cfg.buildOn, cfg.root, runID(), work)
		if err != nil {
			return false, "", err
		}
		defer h.close()
		b.host = h
	}

	m := &manifest{Run: cfg.run, Timeout: cfg.timeout.String(), Parallel: cfg.parallel, Short: cfg.short, Count: cfg.count}
	if m.Parallel <= 0 {
		m.Parallel = t.parallel
	}

	fmt.Fprintf(cfg.out, "building %d test binaries\n", len(pkgs))
	builds := b.buildTests(ctx, pkgs, cfg.jobs)
	if ctx.Err() != nil {
		return false, "", ctx.Err()
	}

	// End-to-end packages get a wisp binary built for the target.
	wispHash := ""
	needsWisp := func(rel string) bool { return rel == "test" || strings.HasPrefix(rel, "test/") }
	if hasMainPackage(filepath.Join(cfg.root, "cmd", "wisp")) && slices.ContainsFunc(pkgs, func(p testPackage) bool { return needsWisp(p.Rel) }) {
		h, err := b.buildBinary(ctx, cfg.root, "./cmd/wisp", "bin/wisp")
		if err != nil {
			return false, "", err
		}
		// The same code as another version, for upgrade tests.
		hn, err := b.buildBinary(ctx, cfg.root, "./cmd/wisp", "bin/wisp-next", "-ldflags=-X main.version="+nextVersion)
		if err != nil {
			return false, "", err
		}
		wispHash = h + "+" + hn
		m.WispBinary = "bin/wisp" + b.exe()
		m.WispNext = "bin/wisp-next" + b.exe()
	}

	cache := loadPassCache(t.name)
	results := map[string]result{}
	keys := map[string]string{}
	for _, bt := range builds {
		p := bt.pkg
		if !bt.success {
			results[p.ImportPath] = result{Package: p.ImportPath, Status: statusBuildFail, Output: bt.output}
			continue
		}
		wh := ""
		if needsWisp(p.Rel) {
			wh = wispHash
		}
		key := cacheKey(t.name, bt.hash, wh, m)
		keys[p.ImportPath] = key
		if !cfg.force && cache.passed(p.ImportPath, key) {
			results[p.ImportPath] = result{Package: p.ImportPath, Status: statusCached}
			continue
		}
		m.Packages = append(m.Packages, manifestPkg{ImportPath: p.ImportPath, Dir: p.Rel, Binary: bt.binary, NeedsWisp: needsWisp(p.Rel)})
	}
	for _, r := range results {
		if r.Status == statusBuildFail {
			printResult(cfg.out, r, true)
		}
	}

	if len(m.Packages) > 0 {
		if err := runRemote(ctx, cfg, t, b, work, m, results); err != nil {
			return false, "", err
		}
	}
	for pkg, key := range keys {
		if r, ok := results[pkg]; ok && r.Status != statusCached {
			cache.record(pkg, key, r.Status)
		}
	}
	cache.save()

	ok, summary = printSummary(cfg.out, t.name, pkgs, results, cfg.run != "", time.Since(start))
	return ok, summary, nil
}

// runRemote uploads the staged binaries and runs them on the target, filling results.
func runRemote(ctx context.Context, cfg config, t target, b *builder, work string, m *manifest, results map[string]result) (err error) {
	if _, err := b.buildBinary(ctx, cfg.root, "./tools/remotetest", agentName); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(b.stage, manifestFile), data, 0o644); err != nil {
		return err
	}
	run := runID()
	tarball := filepath.Join(work, run+".tgz")
	if err := writeTarball(b.stage, tarball); err != nil {
		return err
	}

	r := newRemote(t, work, cfg.out)
	if t.vmCmd != "" {
		defer func() {
			// Release even after an interrupt; the jump host decides whether the VM stops.
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
			defer cancel()
			r.releaseVM(sctx, run, cfg.keepVM)
		}()
		if err := r.acquireVM(ctx, run, cfg.bootTimeout); err != nil {
			return err
		}
	}
	if err := r.connect(ctx); err != nil {
		return err
	}
	defer r.close()

	l, err := r.prepare(ctx, run)
	if err != nil {
		return err
	}
	remoteTar := l.base + l.sep + run + ".tgz"
	fmt.Fprintf(cfg.out, "uploading to %s:%s\n", t.name, l.dir)
	if err := r.upload(ctx, tarball, remoteTar); err != nil {
		return err
	}
	if err := r.unpack(ctx, l, remoteTar); err != nil {
		return err
	}

	fmt.Fprintf(cfg.out, "running %d packages, %d at a time\n", len(m.Packages), m.Parallel)
	runErr := runAgent(ctx, cfg, r, l, b.exe(), m, results)

	anyFailed := runErr != nil
	for _, p := range m.Packages {
		if failed(results[p.ImportPath].Status) {
			anyFailed = true
		}
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	switch {
	case anyFailed && cfg.keep:
		fmt.Fprintf(cfg.out, "kept %s:%s\n", t.name, l.dir)
	default:
		if err := r.remove(cctx, l); err != nil {
			fmt.Fprintf(os.Stderr, "remotetest: cleaning up %s: %v\n", l.dir, err)
		}
	}
	return runErr
}

// runAgent starts the agent over SSH and records each package result as it arrives. Packages without a result count as
// failed.
func runAgent(ctx context.Context, cfg config, r *remote, l layout, exe string, m *manifest, results map[string]result) error {
	cmd := exec.CommandContext(ctx, "ssh", append(r.sshArgs(), r.agentCommand(l, agentName+exe))...)
	// The agent stops its tests when this pipe closes, which happens when ssh exits for any reason.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr := &tailBuffer{max: 64 << 10}
	cmd.Stderr = stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := readResults(stdout, maxLine, cfg.out, func(res result) {
		results[res.Package] = res
		printResult(cfg.out, res, cfg.verbose || failed(res.Status))
	})
	if readErr != nil {
		// ssh would block writing the unread rest of the agent's output, so Wait would never return.
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	missing := 0
	for _, p := range m.Packages {
		if _, ok := results[p.ImportPath]; !ok {
			missing++
			note := "no result from the agent"
			if readErr != nil {
				note += " (reading results failed: " + readErr.Error() + ")"
			}
			results[p.ImportPath] = result{Package: p.ImportPath, Status: statusFail, Output: note + "\n" + stderr.String()}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if readErr != nil {
		return fmt.Errorf("reading agent results: %w (%d packages without a result)", readErr, missing)
	}
	if missing > 0 {
		return fmt.Errorf("agent ended without %d results (%v): %s", missing, waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// readResults reads the agent's output line by line, passing each result to fn and printing any other line. It
// returns the read error, such as a line longer than limit, after which the rest of r is unread.
func readResults(r io.Reader, limit int, out io.Writer, fn func(result)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, min(64<<10, limit)), limit)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		var res result
		if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &res) != nil || res.Package == "" {
			if strings.TrimSpace(line) != "" {
				fmt.Fprintln(out, line)
			}
			continue
		}
		fn(res)
	}
	return sc.Err()
}

func printResult(w io.Writer, r result, withOutput bool) {
	if r.Elapsed > 0 {
		fmt.Fprintf(w, "%-7s %s (%.2fs)\n", strings.ToUpper(r.Status), r.Package, r.Elapsed)
	} else {
		fmt.Fprintf(w, "%-7s %s\n", strings.ToUpper(r.Status), r.Package)
	}
	if withOutput && r.Output != "" {
		for line := range strings.Lines(r.Output) {
			fmt.Fprint(w, "    "+line)
		}
		if !strings.HasSuffix(r.Output, "\n") {
			fmt.Fprintln(w)
		}
	}
}

// printSummary prints the per-package table and reports whether the target passed. With a -run filter, a run in which
// no package ran any test fails, because that almost always means a mistyped filter.
func printSummary(w io.Writer, name string, pkgs []testPackage, results map[string]result, filtered bool, elapsed time.Duration) (bool, string) {
	counts := map[string]int{}
	order := make([]string, 0, len(pkgs))
	for _, p := range pkgs {
		order = append(order, p.ImportPath)
	}
	sort.Strings(order)
	fmt.Fprintf(w, "\n%s summary:\n", name)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  STATUS\tPACKAGE\tTIME")
	for _, pkg := range order {
		r := results[pkg]
		counts[r.Status]++
		t := "-"
		if r.Elapsed > 0 {
			t = fmt.Sprintf("%.2fs", r.Elapsed)
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\n", strings.ToUpper(r.Status), pkg, t)
	}
	tw.Flush()

	ok := counts[statusFail] == 0 && counts[statusBuildFail] == 0
	var parts []string
	for _, s := range []string{statusPass, statusFail, statusBuildFail, statusSkip, statusNoMatch, statusCached} {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	verdict := "ok"
	if !ok {
		verdict = "FAIL"
	} else if filtered && counts[statusNoMatch] > 0 && counts[statusPass]+counts[statusSkip]+counts[statusCached] == 0 {
		ok, verdict = false, "FAIL (-run matched no test)"
	}
	line := fmt.Sprintf("%s: %s: %s in %s", name, verdict, strings.Join(parts, ", "), elapsed.Round(100*time.Millisecond))
	fmt.Fprintln(w, line)
	return ok, line
}

// hasMainPackage reports whether dir holds Go files, which for cmd/wisp means the command exists.
func hasMainPackage(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			return true
		}
	}
	return false
}

// runID names a run uniquely and sortably.
func runID() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
