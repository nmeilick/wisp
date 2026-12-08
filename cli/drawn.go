package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/compose"
	"github.com/nmeilick/wisp/drawn"
	"github.com/nmeilick/wisp/ext/lua"
	"github.com/nmeilick/wisp/record"
)

// drawnTerm adapts the CLI's Terminal to the one drawn views run on.
type drawnTerm struct {
	Terminal
	keys    *keyReader
	once    sync.Once
	resized <-chan struct{}
}

// Read reads through the key reader, so the console takes over a read a cancelled prompt left behind.
func (t *drawnTerm) Read(p []byte) (int, error) { return t.keys.Read(p) }

func (t *drawnTerm) Raw() (func() error, error) {
	restore, err := t.MakeRaw()
	if err != nil {
		return nil, err
	}
	return func() error { restore(); return nil }, nil
}

// Resized follows the terminal's size for the life of the process: drawn views on one console take turns on it.
func (t *drawnTerm) Resized() <-chan struct{} {
	t.once.Do(func() { t.resized, _ = t.Terminal.Resized() })
	return t.resized
}

// console wraps the terminal once, so the launcher and the views it opens share one reader of the keys.
func (a *app) console(term Terminal) *drawn.Console {
	if a.con == nil {
		a.con = drawn.NewConsole(&drawnTerm{Terminal: term, keys: a.keyReaderFor(term)})
	}
	return a.con
}

// loadExtensions reads Lua extension files: each file is one extension named after the file without ".lua"; its
// directory's other .lua files are not loaded, so a script that requires a module names it as a second file joined
// with a comma ("main.lua,lib.lua").
func loadExtensions(specs []string, getwd func() (string, error)) ([]drawn.Extension, error) {
	var out []drawn.Extension
	for _, spec := range specs {
		var ext drawn.Extension
		for i, file := range strings.Split(spec, ",") {
			src, err := readSource(file, getwd)
			if err != nil {
				return nil, err
			}
			name := strings.TrimSuffix(filepath.Base(file), ".lua")
			if i == 0 {
				ext.Name = name
			}
			ext.Modules = append(ext.Modules, lua.Module{Name: name, Source: src})
		}
		out = append(out, ext)
	}
	return out, nil
}

// readSource reads an extension source, relative to the working directory, at most 1 MiB.
func readSource(file string, getwd func() (string, error)) (string, error) {
	p := file
	if !filepath.IsAbs(p) {
		d, err := wd(getwd)
		if err != nil {
			return "", err
		}
		p = filepath.Join(d, p)
	}
	st, err := os.Stat(p)
	if err != nil {
		return "", fail("%v", err)
	}
	if st.Size() > 1<<20 {
		return "", usage("%s is larger than 1 MiB", file)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fail("%v", err)
	}
	return string(b), nil
}

// viewLog is the logger of a drawn view and its extensions. The view owns the terminal, which is where the CLI's own
// log goes, so the view logs only to a logger the embedding program configured (Config.Logger) and otherwise to
// nowhere; a log line would land over the picture or the end line.
func (a *app) viewLog() *slog.Logger {
	if a.cfg.Logger != nil {
		return a.cfg.Logger
	}
	return slog.New(slog.DiscardHandler)
}

// drawnOptions builds the options of a drawn view from attach's flags and the config file.
func (a *app) drawnOptions(cmd *cobra.Command, f *attachFlags, cfg *fileConfig) (drawn.Options, error) {
	o := drawn.Options{
		DetachKey: setting(f.key, f.key != "", a.env("KEY"), cfg.Attach.Key),
		Quiet:     f.quiet,
		Stop:      f.stop,
		ReadOnly:  f.readOnly || f.preview,
		Force:     f.force,
		Label:     f.label,
		NoResize:  f.noResize,
		Logger:    a.viewLog(),
	}
	switch menu := setting(f.menu, f.menu != "", "", cfg.Attach.Menu); menu {
	case "", "session":
	case "full":
		o.Menu = drawn.MenuFull
	case "off":
		o.NoMenu = true
	default:
		return o, usage("--menu %q: expected off, session, or full", menu)
	}
	switch bar := setting(f.bar, f.bar != "", "", cfg.Attach.Bar); bar {
	case "off":
		o.NoBar, o.Bar = true, drawn.BarOff
	case "", "auto", "always":
		o.Bar = drawn.BarMode(bar)
	default:
		return o, usage("--bar %q: expected off, auto, or always", bar)
	}
	switch pos := cfg.Attach.BarPosition; pos {
	case "", "bottom", "top", "pill":
		o.BarPosition = drawn.BarPosition(pos)
	default:
		return o, usage("[attach] bar_position %q: expected bottom, top, or pill", pos)
	}
	switch dt := setting(f.doubleTap, f.doubleTap != "", "", cfg.Attach.DoubleTap); dt {
	case "", "send", "detach", "close":
		o.DoubleTap = drawn.DoubleTap(dt)
	default:
		return o, usage("--double-tap %q: expected send, detach, or close", dt)
	}
	pass, err := parsePass(setting(f.pass, f.pass != "", "", cfg.Attach.Pass))
	if err != nil {
		return o, err
	}
	o.Withhold = drawn.PassBell | drawn.PassNotifications | drawn.PassClipboard | drawn.PassLinks
	o.Withhold &^= pass
	o.AltScreen = f.altScreen || cfg.Attach.AltScreen
	o.Title = f.title || cfg.Attach.Title
	o.BellOthers = cfg.Attach.Bell == nil || *cfg.Attach.Bell
	o.KeepBoxOnEsc = cfg.Attach.EscAside != nil && !*cfg.Attach.EscAside
	o.AssistantKeys = drawn.AssistantKeys{Accept: cfg.Attach.AssistAccept, Dismiss: cfg.Attach.AssistDismiss,
		Pause: cfg.Attach.AssistPause}
	o.BackgroundNotify = f.bgNotify || cfg.Attach.BgNotify
	o.NoDetach = f.noDetach
	o.Theme, o.Glyphs, o.Motion, o.ProdEnv = cfg.Attach.Theme, cfg.Attach.Glyphs, cfg.Attach.Motion, cfg.Attach.ProdEnv
	if c := cfg.Attach.Colors; c != "" && c != "auto" {
		if _, err := compose.ParseColors(c); err != nil {
			return o, usage("[attach] %v", err)
		}
		o.Colors = c
	}
	if _, err := compose.ParseThemeMode(o.Theme); err != nil {
		return o, usage("[attach] %v", err)
	}
	if _, err := compose.ParseGlyphs(o.Glyphs); err != nil {
		return o, usage("[attach] %v", err)
	}
	switch o.Motion {
	case "", "auto", "off":
	default:
		return o, usage("[attach] motion %q: expected auto or off", o.Motion)
	}
	o.History = f.history
	if o.History == 0 {
		o.History = cfg.Attach.History
	}
	if term, ok := a.osTermFor(); ok {
		o.Pager = a.pager(term)
	}
	exts, err := loadExtensions(f.scripts, a.cfg.Getwd)
	if err != nil {
		return o, err
	}
	o.Extensions = exts
	return o, nil
}

// parsePass reads --pass: a list of bell, notifications, clipboard, and links, or none; empty passes all four.
func parsePass(s string) (drawn.Pass, error) {
	all := drawn.PassBell | drawn.PassNotifications | drawn.PassClipboard | drawn.PassLinks
	if s == "" {
		return all, nil
	}
	if s == "none" {
		return 0, nil
	}
	var p drawn.Pass
	for _, w := range strings.Split(s, ",") {
		switch strings.TrimSpace(w) {
		case "bell":
			p |= drawn.PassBell
		case "notifications":
			p |= drawn.PassNotifications
		case "clipboard":
			p |= drawn.PassClipboard
		case "links":
			p |= drawn.PassLinks
		default:
			return 0, usage("--pass %q: expected bell, notifications, clipboard, and links, or none", s)
		}
	}
	return p, nil
}

// osTermFor returns the process's terminal when it can pause its reading for a pager.
func (a *app) osTermFor() (pauser, bool) {
	if a.cfg.Terminal != nil {
		p, ok := a.cfg.Terminal.(pauser)
		return p, ok
	}
	if a.osTerm == nil {
		return nil, false
	}
	return a.osTerm, true
}

// pager shows a session's history in $PAGER (less, or more on Windows) while the terminal's reading pauses.
func (a *app) pager(p pauser) func(ctx context.Context, id api.ID) error {
	return func(ctx context.Context, id api.ID) error {
		svc, err := a.service(ctx)
		if err != nil {
			return err
		}
		scr, err := svc.Session(id).Screen(ctx, api.ViewSpec{Scrollback: true, Unwrap: true})
		if err != nil {
			return err
		}
		resume, ok := p.Pause()
		if !ok {
			return fail("this terminal cannot hand its keys to a pager")
		}
		defer resume()
		pager := strings.Fields(a.getenv("PAGER"))
		if len(pager) == 0 {
			pager = []string{"less", "-R"}
			if runtime.GOOS == "windows" {
				pager = []string{"more"}
			}
		}
		c := exec.CommandContext(ctx, pager[0], pager[1:]...)
		c.Stdin = strings.NewReader(scr.Text)
		c.Stdout, c.Stderr = a.stdout, a.stderr
		// The pager gets this command's environment without its credentials.
		c.Env = a.childEnv()
		return c.Run()
	}
}

// childEnv is the environment of programs this command runs on the terminal, such as a pager or an editor: its own,
// without credentials.
func (a *app) childEnv() []string {
	environ := a.cfg.Environ
	if environ == nil {
		environ = os.Environ
	}
	var env []string
	for _, e := range environ() {
		name, _, _ := strings.Cut(e, "=")
		if strings.HasPrefix(name, a.prefix+"TOKEN") {
			continue
		}
		env = append(env, e)
	}
	return env
}

// lastDetached is the session this user detached from last on this server, of those that still exist.
func (a *app) lastDetached(ctx context.Context) (string, error) {
	svc, err := a.service(ctx)
	if err != nil {
		return "", err
	}
	for _, id := range a.detachedIDs() {
		if _, err := svc.Session(api.ID(id)).Status(ctx); err == nil {
			return id, nil
		}
	}
	return "", fail("no session to return to: none this user detached from still exists")
}

// detachedNumbers lists the sessions this user detached from on this server as "#N", most recent first.
func (a *app) detachedNumbers(ctx context.Context, svc wisp.Service) []string {
	var out []string
	for _, id := range a.detachedIDs() {
		if info, err := svc.Session(api.ID(id)).Status(ctx); err == nil && info.Number > 0 {
			out = append(out, fmt.Sprintf("#%d", info.Number))
		}
	}
	return out
}

// useDrawn reports whether an attach draws: the default in a terminal, unless --raw or 'raw = true' in [attach].
func useDrawn(f *attachFlags, cfg *fileConfig) bool {
	switch {
	case f.drawn:
		return true
	case f.raw:
		return false
	default:
		return !cfg.Attach.Raw
	}
}

// drawnAttach runs a drawn view and exits with its result's code.
func (a *app) drawnAttach(ctx context.Context, cmd *cobra.Command, o drawn.Options, term Terminal) error {
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	if self := a.env("SESSION"); self != "" && o.Session != "" {
		if id, err := svc.Resolve(ctx, o.Session); err == nil && string(id) == self {
			return usage("a session cannot be attached from its own terminal")
		}
	}
	var res drawn.Result
	for {
		if res, err = drawn.Attach(ctx, svc, a.console(term), o); err != nil {
			return err
		}
		if res.How == drawn.HowDetached && res.Session != "" {
			a.rememberDetached(string(res.Session))
		}
		if res.How != drawn.HowSwitch {
			break
		}
		// The menu's l opens the launcher; its ! shows the session that needs the person, in a view like this one.
		if res.Target == "" {
			return a.launchWith(ctx, cmd, o, term, launchExtra{})
		}
		if self := a.env("SESSION"); self != "" && string(res.Target) == self {
			fmt.Fprintf(a.stderr, "%s: the session that needs you is this terminal's own\n", a.name)
			return nil
		}
		o.Session, o.Group, o.Front, o.EndWith = string(res.Target), "", "", ""
	}
	code := res.Code
	if res.How == drawn.HowRemoved {
		code = exitEnded
	}
	if code != 0 {
		return exitWith(code, "")
	}
	return nil
}

// launch runs the launcher: a bare 'wisp' in a terminal, or attach without a session.
func (a *app) launch(ctx context.Context, cmd *cobra.Command, f *attachFlags, term Terminal) error {
	cfg, err := a.config(cmd)
	if err != nil {
		return err
	}
	tmpl, err := a.drawnOptions(cmd, f, cfg)
	if err != nil {
		return err
	}
	return a.launchWith(ctx, cmd, tmpl, term, launchExtra{noKeys: f.noKeys})
}

// launchExtra are the launcher's own settings: a viewer of one session (only), without keys.
type launchExtra struct {
	only   int
	noKeys bool
}

// launchWith runs the launcher with tmpl as the template of the views it opens.
func (a *app) launchWith(ctx context.Context, cmd *cobra.Command, tmpl drawn.Options, term Terminal, x launchExtra) error {
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	tmpl.Session, tmpl.Group, tmpl.Front, tmpl.EndWith = "", "", "", ""
	o := drawn.LaunchOptions{DetachKey: tmpl.DetachKey, Attach: tmpl, Shell: a.shell(), Logger: a.viewLog(),
		History: tmpl.Pager, NoKeys: x.noKeys, Only: x.only,
		LastDetached: func() []string { return a.detachedNumbers(ctx, svc) }}
	if self := a.env("SESSION"); self != "" {
		o.Self = api.ID(self)
		if info, err := svc.Session(o.Self).Status(ctx); err == nil {
			o.Nested = info.Number
		}
	}
	o.Play = func(ctx context.Context, path string) (int, error) {
		fh, err := os.Open(path)
		if err != nil {
			return 1, err
		}
		defer fh.Close()
		if err := record.Play(ctx, fh, a.console(term), record.PlayOptions{}); err != nil && ctx.Err() == nil {
			return 1, err
		}
		return 0, nil
	}
	o.Entries = func() ([]lua.StartEntry, error) {
		sf, err := a.loadStartFile(cmd)
		if err != nil || sf == nil {
			return nil, err
		}
		var out []lua.StartEntry
		for _, e := range sf.Entries() {
			out = append(out, lua.StartEntry{ID: e.ID, Group: e.Group})
		}
		return out, nil
	}
	o.Start = func(ctx context.Context, id string) (int, error) {
		err := a.runStart(ctx, cmd, []string{id}, startFlags{detached: true, quiet: true})
		return codeOf(err), nil
	}
	code, err := drawn.Launch(ctx, svc, a.console(term), o)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitWith(code, "")
	}
	return nil
}

// shell is the program of new shell sessions: $SHELL, else sh (cmd.exe on Windows).
func (a *app) shell() []string {
	if s := a.getenv("SHELL"); s != "" {
		return []string{s}
	}
	if runtime.GOOS == "windows" {
		if c := a.getenv("COMSPEC"); c != "" {
			return []string{c}
		}
		return []string{"cmd.exe"}
	}
	return []string{"sh"}
}

// codeOf is the exit code an error ends a command with.
func codeOf(err error) int {
	if err == nil {
		return 0
	}
	if e, ok := errors.AsType[*exitError](err); ok {
		return e.code
	}
	if e, ok := errors.AsType[*api.Error](err); ok {
		return exitCodeOf(e)
	}
	return exitError1
}

// noTerminal is the error of drawn commands outside a terminal.
func noTerminal(what string) error {
	return usage("%s needs a terminal", what)
}
