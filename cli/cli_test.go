package cli

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// harness runs the CLI in memory against a wisptest service.
type harness struct {
	t     *testing.T
	svc   *wisptest.Service
	env   map[string]string
	dir   string
	stdin string
	term  Terminal
	// wrap, when set, is what Connect returns instead of svc.
	wrap wisp.Service
	// notRunning is a socket where Connect finds no server.
	notRunning string
	// target is what the last Connect was asked for.
	target Target
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	// Like the wisp command's own server, the fake records wherever the user asks.
	return &harness{t: t, svc: wisptest.New(wisptest.Options{AllowOutsideDir: true}), dir: dir,
		env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "config"), "PATH": "/bin"}}
}

type out struct {
	stdout, stderr string
	code           int
}

func (h *harness) run(args ...string) out {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cfg := Config{
		Connect: func(_ context.Context, t Target) (wisp.Service, error) {
			if t.Socket != "" && t.Socket == h.notRunning {
				return nil, ErrNotRunning
			}
			h.target = t
			if h.wrap != nil {
				return h.wrap, nil
			}
			return h.svc, nil
		},
		Stdin:  strings.NewReader(h.stdin),
		Stdout: &stdout,
		Stderr: &stderr,
		LookupEnv: func(k string) (string, bool) {
			v, ok := h.env[k]
			return v, ok
		},
		Environ:  func() []string { return []string{"PATH=/bin", "TERM_PROGRAM=x", "HOME=/h", "WISP_SOCKET=/s"} },
		Getwd:    func() (string, error) { return h.dir, nil },
		Terminal: h.term,
	}
	code := Main(ctx, cfg, args)
	return out{stdout.String(), stderr.String(), code}
}

// start starts a scripted session.
func (h *harness) start(name string) *wisptest.Session {
	h.t.Helper()
	s, err := h.svc.Start(context.Background(), api.Spec{Name: name, Program: api.Program{Argv: []string{"sh"}}})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.svc.Script(s.ID())
}

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEveryCommandHasHelp(t *testing.T) {
	h := newHarness(t)
	root := newApp(Config{}).rootCommand()
	for _, c := range root.Commands() {
		paths := [][]string{{c.Name()}}
		for _, sub := range c.Commands() {
			paths = append(paths, []string{c.Name(), sub.Name()})
		}
		for _, p := range paths {
			r := h.run(append(p, "--help")...)
			if r.code != 0 || len(r.stdout) < 100 {
				t.Errorf("%v --help: code %d, stdout %q, stderr %q", p, r.code, r.stdout, r.stderr)
			}
		}
	}
}

func TestRunBuildsSpec(t *testing.T) {
	h := newHarness(t)
	r := h.run("run", "-n", "build", "-s", "80x24", "-E", "FOO=bar", "--meta", "k=v", "--alert", "err=ERROR",
		"--", "make", "-j", "--x")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	id := api.ID(strings.TrimSpace(r.stdout))
	info := h.svc.Script(id).Info()
	if info.Name != "build" || info.Terminal.Cols != 80 || info.Terminal.Rows != 24 || info.Meta["k"] != "v" {
		t.Fatalf("session: %+v %+v", info, info.Terminal)
	}
	if got := strings.Join(info.Process.Argv, " "); got != "make -j --x" {
		t.Fatalf("argv %q", got)
	}
	if info.Process.Dir != h.dir {
		t.Fatalf("dir %q, want %q", info.Process.Dir, h.dir)
	}
	if len(info.Attention.Alerts) != 1 || info.Attention.Alerts[0] != "err" {
		t.Fatalf("alerts %v", info.Attention.Alerts)
	}
}

func TestRunEnvironment(t *testing.T) {
	got := newApp(Config{Environ: func() []string {
		return []string{"PATH=/bin", "TERM_PROGRAM=x", "WISP_SOCKET=/s", "FOO=old", "TERM=xterm", "WISP_SELF=parent",
			"WISP_TOKENS=a b", "WISP_REMOTE_SECRET=c"}
	}}).programEnv(false, []string{"FOO=new"})
	want := "PATH=/bin FOO=new"
	if strings.Join(got, " ") != want {
		t.Fatalf("env %q, want %q", got, want)
	}
	if clean := newApp(Config{}).programEnv(true, []string{"A=1"}); strings.Join(clean, " ") != "A=1" {
		t.Fatalf("clean env %q", clean)
	}
}

func TestRemotesLiveBesideTheConfigFile(t *testing.T) {
	a := newApp(Config{LookupEnv: func(k string) (string, bool) { return "/home/u", k == "HOME" }})
	p, err := a.remotesPath()
	if err != nil || p != filepath.Join(filepath.Dir(a.defaultConfigPath()), "remotes.toml") {
		t.Fatalf("remotes at %q (%v), config at %q", p, err, a.defaultConfigPath())
	}
}

func TestGlobalFlagsGoAfterTheCommand(t *testing.T) {
	h := newHarness(t)
	h.start("a")
	if r := h.run("list", "--socket", "/x.sock"); r.code != 0 || h.target.Socket != "/x.sock" {
		t.Fatalf("list --socket: %+v, target %+v", r, h.target)
	}
}

func TestConfigRejectsABadAssistantKey(t *testing.T) {
	h := newHarness(t)
	h.env["WISP_CONFIG"] = h.writeFile("c.toml", "[attach]\nassistant_pause = \"x\"\n")
	if r := h.run("config", "validate"); r.code == 0 || !strings.Contains(r.stderr, "attach.assistant_pause") {
		t.Fatalf("config validate: %+v", r)
	}
}

func TestHelpEnvAndConfigShowAreComplete(t *testing.T) {
	h := newHarness(t)
	env := h.run("help", "env").stdout
	for _, v := range []string{"WISP_REMOTE", "WISP_TOKEN ", "WISP_TOKENS", "WISP_START", "SHELL", "COMSPEC", "PAGER"} {
		if !strings.Contains(env, v) {
			t.Errorf("help env leaves out %s", v)
		}
	}
	h.env["WISP_CONFIG"] = ""
	show := h.run("config", "show").stdout
	section := ""
	for _, line := range strings.Split(configTemplate, "\n") {
		if strings.HasPrefix(line, "[") {
			section = strings.Trim(line, "[]")
			continue
		}
		key, _, ok := strings.Cut(strings.TrimPrefix(line, "# "), " = ")
		if !ok || section == "alerts" || strings.ContainsAny(key, " #") {
			continue
		}
		if !strings.Contains(show, "\n"+section+"."+key+" = ") {
			t.Errorf("config show leaves out %s.%s", section, key)
		}
	}
}

// specCatcher keeps the spec of the last start.
type specCatcher struct {
	wisp.Service
	spec api.Spec
}

func (c *specCatcher) Start(ctx context.Context, spec api.Spec) (wisp.Session, error) {
	c.spec = spec
	return c.Service.Start(ctx, spec)
}

func TestConfigPrecedence(t *testing.T) {
	h := newHarness(t)
	cfgDir := filepath.Join(h.dir, "config", "wisp")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[run]\nsize = \"100x30\"\ncolors = \"light\"\n[alerts]\nask = { match = \"proceed\", icase = true }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	size := func(args ...string) string {
		r := h.run(append(append([]string{"run"}, args...), "sh")...)
		if r.code != 0 {
			t.Fatalf("run: %+v", r)
		}
		info := h.svc.Script(api.ID(strings.TrimSpace(r.stdout))).Info()
		return fmt.Sprintf("%dx%d", info.Terminal.Cols, info.Terminal.Rows)
	}
	if got := size(); got != "100x30" {
		t.Errorf("file: %s", got)
	}
	starts := &specCatcher{Service: h.svc}
	h.wrap = starts
	h.run("run", "sh")
	h.wrap = nil
	if c := starts.spec.Colors; c == nil || c.Bg != api.RGB(0xf5, 0xf5, 0xf0) {
		t.Errorf("[run] colors: %+v", c)
	}
	h.env["WISP_SIZE"] = "90x20"
	if got := size(); got != "90x20" {
		t.Errorf("env over file: %s", got)
	}
	if got := size("-s", "80x24"); got != "80x24" {
		t.Errorf("flag over env: %s", got)
	}
	h.env["WISP_CONFIG"] = ""
	delete(h.env, "WISP_SIZE")
	if got := size(); got != "120x40" {
		t.Errorf("empty WISP_CONFIG reads no file: %s", got)
	}
	h.env["WISP_CONFIG"] = filepath.Join(h.dir, "missing.toml")
	if r := h.run("run", "sh"); r.code != 1 || !strings.Contains(r.stderr, "missing.toml") {
		t.Errorf("a named config file that is missing fails: %+v", r)
	}
}

func TestAttachHistoryDefaultAndConfigZero(t *testing.T) {
	h := newHarness(t)
	if show := h.run("config", "show").stdout; !strings.Contains(show, "\nattach.history = 10000\n") {
		t.Fatalf("the default history is not in config show:\n%s", show)
	}
	cfgDir := filepath.Join(h.dir, "config", "wisp")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[attach]\nhistory = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if show := h.run("config", "show").stdout; !strings.Contains(show, "\nattach.history = 0\n") {
		t.Fatalf("an explicit zero does not override the default:\n%s", show)
	}
}

func TestWaitOutcomes(t *testing.T) {
	h := newHarness(t)
	sc := h.start("w")
	sc.Print("hello\r\n")
	r := h.run("wait", "w", "-m", "hello")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "met match#0 "+string(sc.ID())+" seq=") {
		t.Fatalf("met: %+v", r)
	}
	if r := h.run("wait", "w", "-m", "nope", "-t", "20ms"); r.code != exitTimeout || !strings.HasPrefix(r.stdout, "timeout - ") {
		t.Fatalf("timeout: %+v", r)
	}
	if r := h.run("wait", "w", "-m", "nope", "--fail", "hel", "-t", "1s"); r.code != exitError1 || !strings.HasPrefix(r.stdout, "failed fail#1") {
		t.Fatalf("fail: %+v", r)
	}
	if r := h.run("wait", "w", "-m", "hello", "--and", "-m", "nope", "-t", "20ms"); r.code != exitTimeout {
		t.Fatalf("and: %+v", r)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		sc.Exit(2)
	}()
	r = h.run("wait", "w", "-m", "nope", "-t", "5s")
	if r.code != exitEnded || !strings.Contains(r.stdout, "exit=2") {
		t.Fatalf("ended: %+v", r)
	}
	if r := h.run("wait", "w", "-e", "-j"); r.code != 0 || !strings.Contains(r.stdout, `"outcome": "met"`) {
		t.Fatalf("json: %+v", r)
	}
}

func TestWaitUsage(t *testing.T) {
	h := newHarness(t)
	h.start("w")
	for _, args := range [][]string{
		{"wait", "w"},
		{"wait", "w", "-m", "x", "-t", "5"},
		{"wait", "w", "--and", "-m", "x"},
		{"wait", "w", "x", "-m", "y"},
		{"wait", "bad name!"},
	} {
		if r := h.run(args...); r.code != exitUsage {
			t.Errorf("%v: %+v", args, r)
		}
	}
}

func TestWaitHitUnknownAlertFailsAtOnce(t *testing.T) {
	h := newHarness(t)
	h.start("w")
	if r := h.run("alert", "add", "w", "err=ERROR"); r.code != 0 {
		t.Fatalf("alert add: %+v", r)
	}
	start := time.Now()
	r := h.run("wait", "w", "--hit", "aprove", "-t", "30s")
	if r.code != exitUsage || !strings.Contains(r.stderr, "aprove") || !strings.Contains(r.stderr, "err") ||
		time.Since(start) > 5*time.Second {
		t.Fatalf("an unknown alert: %+v", r)
	}
}

func TestDoTypesThenWaitsForNewText(t *testing.T) {
	h := newHarness(t)
	sc := h.start("sh")
	sc.Print("$ ")
	go func() {
		eventually(t, "the input", func() bool { return len(sc.Inputs()) == 1 })
		sc.Print("make\r\nok\r\n$ ")
	}()
	r := h.run("do", "sh", "-s", "make", "-k", "<Enter>", "-m", "$ ", "-w", "5s")
	if r.code != 0 || !strings.HasPrefix(r.stdout, "met match#0") {
		t.Fatalf("do: %+v", r)
	}
	in := sc.Inputs()[0]
	if len(in.Steps) != 2 || in.Steps[0].Text != "make" || in.Steps[1].Keys[0] != "enter" {
		t.Fatalf("batch %+v", in.Steps)
	}
	if r := h.run("do", "sh", "--unless-attached", "-k", "x", "--if-input-seq", "99"); r.code != exitGuard ||
		!strings.Contains(r.stdout, "guard input_seq") {
		t.Fatalf("guard: %+v", r)
	}
}

func TestDoPlan(t *testing.T) {
	a := newApp(Config{LookupEnv: func(k string) (string, bool) { return "pw", k == "PW" }})
	steps, err := a.planDo([]flagEvent{{"keys", "ab<C-c>"}, {"sleep", "100ms"}, {"mouse", "left,3,4"}, {"match", "x"},
		{"within", "2s"}, {"secret", "PW"}, {"sleep", "5s"}, {"resize", "80x24"}, {"ended", "true"}}, api.DefaultLimits(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 6 {
		t.Fatalf("got %d steps: %+v", len(steps), steps)
	}
	b := steps[0].batch
	if len(b.Steps) != 5 || b.Steps[1].Keys[0] != "C-c" || b.Steps[2].Sleep == 0 || b.Steps[3].Mouse.Action != api.MousePress {
		t.Fatalf("batch %+v", b.Steps)
	}
	if !steps[1].isWait || steps[1].within != 2*time.Second || steps[1].typed != "ab" {
		t.Fatalf("wait %+v", steps[1])
	}
	if s := steps[2].batch; s == nil || !s.Steps[0].Secret || s.Require.HiddenInput == nil {
		t.Fatalf("secret %+v", steps[2])
	}
	if !steps[3].isSleep || steps[4].cols != 80 || !steps[5].isWait {
		t.Fatalf("tail %+v", steps[3:])
	}
	if _, err := a.planDo([]flagEvent{{"secret", "NOPE"}}, api.DefaultLimits(), false); err == nil {
		t.Fatal("an unset secret variable must fail")
	}
}

func TestKeyNotation(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
	}{
		{":wq<Enter>", `[{"text":":wq"},{"keys":["enter"]}]`},
		{"a < b", `[{"text":"a < b"}]`},
		{"<C-c><Esc>", `[{"keys":["C-c","escape"]}]`},
		{"x<LT>y\n", `[{"text":"x<y"},{"keys":["enter"]}]`},
		{"<C-->", `[{"keys":["C--"]}]`},
	} {
		steps, err := parseKeys(tc.in)
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		b, _ := api.Encode(steps)
		if string(b) != tc.want {
			t.Errorf("%q: got %s, want %s", tc.in, b, tc.want)
		}
	}
	if _, err := parseKeys("<Entr>"); err == nil {
		t.Error("a misspelled key must fail")
	}
	h := newHarness(t)
	sc := h.start("k")
	if r := h.run("key", "k", "-v", "<Up>"); r.code != 0 {
		t.Fatalf("key: %+v", r)
	}
	if st := sc.Inputs()[0].Steps; st[0].Text != "-v" || st[1].Keys[0] != "up" {
		t.Fatalf("steps %+v", st)
	}
}

func TestListStatusAndJSON(t *testing.T) {
	h := newHarness(t)
	a := h.start("alpha")
	b := h.start("beta")
	b.Exit(0)
	a.Bell()
	r := h.run("list")
	if r.code != 0 || !strings.Contains(r.stdout, "alpha") || !strings.Contains(r.stdout, "bell") ||
		!strings.Contains(r.stdout, "done") {
		t.Fatalf("list: %+v", r)
	}
	r = h.run("list", "-j", "--state", "running")
	var list api.SessionList
	if err := api.DecodeLenient([]byte(r.stdout), &list); err != nil || len(list.Sessions) != 1 || list.Sessions[0].Name != "alpha" {
		t.Fatalf("list -j: %v %+v", err, r)
	}
	if r := h.run("status", "alpha"); r.code != 0 || !strings.Contains(r.stdout, "command:") {
		t.Fatalf("status: %+v", r)
	}
	if r := h.run("status", "nope"); r.code != exitError1 {
		t.Fatalf("status of a missing session: %+v", r)
	}
}

func TestStopRemovePatterns(t *testing.T) {
	h := newHarness(t)
	h.start("job-1")
	h.start("job-2")
	h.start("other")
	r := h.run("stop", "job-*", "-j")
	if r.code != 0 || strings.Count(r.stdout, `"ok": true`) != 2 {
		t.Fatalf("stop: %+v", r)
	}
	if r := h.run("remove", "other"); r.code != exitError1 {
		t.Fatalf("removing a running session: %+v", r)
	}
	if r := h.run("remove", "job-*"); r.code != 0 {
		t.Fatalf("remove: %+v", r)
	}
	if r := h.run("remove", "nothing-*"); r.code != exitError1 {
		t.Fatalf("a pattern that matches nothing: %+v", r)
	}
	if r := h.run("remove", "-f", "nothing-*", "other"); r.code != 0 {
		t.Fatalf("remove -f: %+v", r)
	}
	if got, _ := h.svc.List(context.Background(), api.Filter{}); len(got) != 0 {
		t.Fatalf("left: %+v", got)
	}
}

func TestInputToEndedSessionExits4(t *testing.T) {
	h := newHarness(t)
	sc := h.start("e")
	sc.Exit(0)
	if r := h.run("type", "e", "x"); r.code != exitEnded {
		t.Fatalf("type: %+v", r)
	}
}

func TestViewAndPatch(t *testing.T) {
	h := newHarness(t)
	sc := h.start("v")
	sc.SetScreen("one\ntwo")
	if r := h.run("view", "v", "--numbers"); r.code != 0 || r.stdout != "1  one\n2  two\n" {
		t.Fatalf("view: %q", r.stdout)
	}
	if r := h.run("view", "v", "-j"); r.code != 0 || !strings.Contains(r.stdout, `"screen"`) {
		t.Fatalf("view -j: %+v", r)
	}
	if r := h.run("rename", "v", "w"); r.code != 0 || sc.Info().Name != "w" {
		t.Fatalf("rename: %+v", r)
	}
	if r := h.run("update", "w", "--meta", "a=1", "--attention", "look"); r.code != 0 {
		t.Fatalf("update: %+v", r)
	}
	if info := sc.Info(); info.Meta["a"] != "1" || info.Attention.Flag != "look" {
		t.Fatalf("patched %+v", info)
	}
	if r := h.run("update", "w"); r.code != exitUsage {
		t.Fatalf("an empty update: %+v", r)
	}
}

func TestAlertsAndEvents(t *testing.T) {
	h := newHarness(t)
	sc := h.start("a")
	if r := h.run("alert", "add", "a", "err=ERROR", "--icase"); r.code != 0 {
		t.Fatalf("alert add: %+v", r)
	}
	if r := h.run("alert", "list", "-j"); !strings.Contains(r.stdout, `"err"`) {
		t.Fatalf("alert list: %+v", r)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		sc.Bell()
	}()
	r := h.run("events", "a", "--count", "1", "-t", "5s")
	if r.code != 0 || !strings.Contains(r.stdout, "a  bell") {
		t.Fatalf("events: %+v", r)
	}
	if r := h.run("events", "a", "--count", "1", "-t", "30ms"); r.code != exitTimeout {
		t.Fatalf("events timeout: %+v", r)
	}
}

func TestVersionAndHelpAgent(t *testing.T) {
	h := newHarness(t)
	r := h.run("version", "-j")
	var v map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil || v["api"] != "v1" || v["daemon"] != false {
		t.Fatalf("version -j: %v %q", err, r.stdout)
	}
	if r := h.run("help", "agent"); !strings.HasPrefix(r.stdout, "---\nname: wisp") {
		t.Fatalf("help agent: %q", r.stdout[:min(40, len(r.stdout))])
	}
	h.svc = wisptest.New(wisptest.Options{Features: []string{api.FeatureEvents}})
	h.start("x")
	if r := h.run("token", "list", "x"); r.code != exitError1 || !strings.Contains(r.stderr, "feature locks") {
		t.Fatalf("tokens without locks: %+v", r)
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]time.Duration{"0": 0, "500ms": 500 * time.Millisecond, "1m30s": 90 * time.Second, "2d": 48 * time.Hour} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"5", "", "1x", "-1s"} {
		if _, err := parseDuration(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
	for in, want := range map[string]byte{"^Q": 0x11, "<C-a>": 1, "Ctrl-b": 2, "x": 'x'} {
		if got, err := parseEscapeKey(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
}

func TestRecordAndGroups(t *testing.T) {
	h := newHarness(t)
	sc := h.start("r")
	r := h.run("record", "start", "r", "flow.trace", "-j")
	var rec api.Recording
	if err := api.DecodeLenient([]byte(r.stdout), &rec); r.code != 0 || err != nil || rec.Path != filepath.Join(h.dir, "flow.trace") {
		t.Fatalf("record start: %v %+v", err, r)
	}
	if r := h.run("record", "mark", "r", "here"); r.code != 0 {
		t.Fatalf("record mark: %+v", r)
	}
	if r := h.run("record", "stop", "r"); r.code != 0 || !strings.HasPrefix(r.stdout, "request ") {
		t.Fatalf("record stop: %+v", r)
	}
	if r := h.run("record", "stop", "r"); r.code != exitError1 {
		t.Fatalf("stopping no recording: %+v", r)
	}
	file := filepath.Join(h.dir, "live.cast")
	go func() {
		eventually(t, "the live stream", func() bool { c := sc.Info().Clients; return c != nil && c.Previews == 1 })
		sc.Print("recorded")
		sc.Exit(0)
	}()
	if r = h.run("record", "live", "r", file); r.code != 0 {
		t.Fatalf("record live: %+v", r)
	}
	data, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(data), `{"version":2`) || !strings.Contains(string(data), "recorded") {
		t.Fatalf("cast: %v %q", err, data)
	}
	if r := h.run("group", "apply", "dev", "--member", "ed=vim -n"); r.code != 0 {
		t.Fatalf("group apply: %+v", r)
	}
	if r := h.run("group", "list", "-j"); r.code != 0 || !strings.Contains(r.stdout, `"dev"`) {
		t.Fatalf("group list: %+v", r)
	}
	if r := h.run("view", "r", "-f", "png"); r.code != 0 || !strings.HasPrefix(r.stdout, "\x89PNG") {
		t.Fatalf("png: code %d stderr %q", r.code, r.stderr)
	}
}

func TestSuggestionsPauseAndAssistantInput(t *testing.T) {
	h := newHarness(t)
	// Assistant input right after the accepted suggestion would wait for the person's quiet time otherwise.
	s, err := h.svc.Start(context.Background(), api.Spec{Group: "pair", Member: "sh", Program: api.Program{Argv: []string{"sh"}},
		Policy: api.Policy{Assistant: api.AssistantPolicy{Yield: api.YieldOff}}})
	if err != nil {
		t.Fatal(err)
	}
	sc := h.svc.Script(s.ID())
	if o := h.run("suggestion", "add", "pair/sh", "make test", "--note", "tests next"); o.code != 0 {
		t.Fatalf("add: %+v", o)
	}
	if o := h.run("suggestion", "list"); o.code != 0 || o.stdout != "pair/sh\tassistant\t\"make test\"\t\"tests next\"\n" {
		t.Fatalf("list: %+v", o)
	}
	if o := h.run("suggestion", "accept", "pair/sh", "--enter"); o.code != 0 || o.stdout != "make test\n" {
		t.Fatalf("accept: %+v", o)
	}
	in := sc.Inputs()
	if len(in) != 1 || in[0].Assistant || in[0].Steps[0].Paste != "make test" || in[0].Steps[1].Keys[0] != "enter" {
		t.Fatalf("accepted input %+v", in)
	}
	if o := h.run("suggestion", "list"); o.stdout != "" {
		t.Fatalf("list after accept: %+v", o)
	}
	if o := h.run("suggestion", "accept", "pair/sh"); o.code != 1 {
		t.Fatalf("accept without a proposal: %+v", o)
	}

	h.env["WISP_ASSISTANT"] = "1"
	if o := h.run("key", "pair/sh", "x"); o.code != 0 {
		t.Fatalf("key: %+v", o)
	}
	if in := sc.Inputs(); !in[len(in)-1].Assistant {
		t.Fatalf("input not marked as an assistant's: %+v", in[len(in)-1])
	}
	if o := h.run("pause", "pair/sh"); o.code != 0 || !sc.Info().Attention.Assistant.Paused {
		t.Fatalf("pause: %+v", o)
	}
}

func TestAllowLowerServerReachesConnect(t *testing.T) {
	h := newHarness(t)
	h.start("a")
	if r := h.run("ls"); r.code != 0 || h.target.AllowLowerServer {
		t.Fatalf("default: code %d, allow %v, stderr %q", r.code, h.target.AllowLowerServer, r.stderr)
	}
	if r := h.run("--allow-lower-server", "ls"); r.code != 0 || !h.target.AllowLowerServer {
		t.Errorf("flag: code %d, allow %v, stderr %q", r.code, h.target.AllowLowerServer, r.stderr)
	}
	cfgDir := filepath.Join(h.dir, "config", "wisp")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[client]\nallow_lower_server = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := h.run("ls"); r.code != 0 || !h.target.AllowLowerServer {
		t.Errorf("config: code %d, allow %v, stderr %q", r.code, h.target.AllowLowerServer, r.stderr)
	}
	if r := h.run("--allow-lower-server=false", "ls"); r.code != 0 || h.target.AllowLowerServer {
		t.Errorf("flag over config: code %d, allow %v, stderr %q", r.code, h.target.AllowLowerServer, r.stderr)
	}
}
