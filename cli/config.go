package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn"
	"github.com/nmeilick/wisp/internal/endpoint"
)

// defaultAttachHistory is how many rows of a session an attach writes into the terminal's scrollback, so the
// terminal's own scroll keys keep working. A config file's [attach] history overrides it, including with 0.
const defaultAttachHistory = 10000

// fileConfig is the config file, config.toml in the user's config directory. Only the CLI reads it.
type fileConfig struct {
	Run    runConfig        `toml:"run"`
	Alerts map[string]any   `toml:"alerts"`
	Attach attachConfig     `toml:"attach"`
	PNG    pngConfig        `toml:"png"`
	Daemon daemonFileConfig `toml:"daemon"`
	Client clientFileConfig `toml:"client"`
	alerts []api.Alert      // Alerts, checked
	source string           // the file it came from; empty when no file was read
}

type runConfig struct {
	Size         string `toml:"size"`
	Scrollback   string `toml:"scrollback"`
	DetachedIdle string `toml:"detached_idle"`
	MaxLifetime  string `toml:"max_lifetime"`
	Colors       string `toml:"colors"`
}

type attachConfig struct {
	Key           string `toml:"key"`
	Raw           bool   `toml:"raw"`
	Menu          string `toml:"menu"`
	Bar           string `toml:"bar"`
	BarPosition   string `toml:"bar_position"`
	DoubleTap     string `toml:"double_tap"`
	Pass          string `toml:"pass"`
	AltScreen     bool   `toml:"alt_screen"`
	Title         bool   `toml:"title"`
	Bell          *bool  `toml:"bell"`
	EscAside      *bool  `toml:"esc_aside"`
	AssistAccept  string `toml:"assistant_accept"`
	AssistDismiss string `toml:"assistant_dismiss"`
	AssistPause   string `toml:"assistant_pause"`
	BgNotify      bool   `toml:"background_notify"`
	FilterQueries bool   `toml:"filter_queries"`
	OnSlow        string `toml:"on_slow"`
	History       int    `toml:"history"`
	// Theme, Glyphs, Motion, and ProdEnv set the drawn view's look and what counts as production.
	Theme   string   `toml:"theme"`
	Glyphs  string   `toml:"glyphs"`
	Motion  string   `toml:"motion"`
	Colors  string   `toml:"colors"`
	ProdEnv []string `toml:"prod_env"`
}

type pngConfig struct {
	Fonts    []string `toml:"fonts"`
	FontSize int      `toml:"font_size"`
	Theme    string   `toml:"theme"`
	Scale    int      `toml:"scale"`
}

type daemonFileConfig struct {
	Persist       bool   `toml:"persist"`
	SealKey       string `toml:"seal_key"`
	RecordSecrets string `toml:"record_secrets"`
	RecordInput   bool   `toml:"record_input"`
	KeepEnded     string `toml:"keep_ended"`
	RecordMax     string `toml:"record_max"`
	RecordQuota   string `toml:"record_quota"`
}

type clientFileConfig struct {
	AllowLowerServer bool `toml:"allow_lower_server"`
}

// configTemplate is what 'config init' writes: every setting, commented out at its default.
const configTemplate = `# wisp configuration. Precedence: command-line flags, then WISP_ environment variables, then this file,
# then built-in defaults. See 'wisp help config'.

[run]
# size = "120x40"          # default terminal size (WxH), also WISP_SIZE
# scrollback = ""          # default history memory, such as "8M" (empty: the server's), also WISP_SCROLLBACK
# detached_idle = ""       # stop sessions this long without viewers, such as "30m" (empty: no limit)
# max_lifetime = ""        # stop sessions this long after they started, such as "24h" (empty: no limit)
# colors = ""              # colors programs are told they run on: light, dark, or "#fg,#bg" (empty: the view's terminal's)

[alerts]
# alerts every 'wisp run' adds (--no-default-alerts leaves them out)
# approve = "Do you want to proceed?"
# error = { match = "^ERROR", regex = true, icase = false }

[attach]
# key = "^Q"               # the detach key, also WISP_KEY
# raw = false              # pass output through instead of drawing it
# menu = "session"         # drawn: off (the key detaches), session, or full
# bar = "auto"             # drawn: auto (shown while it has news), always, or off
# bar_position = "bottom"  # drawn: bottom, top, or pill (a corner pill that takes no row)
# double_tap = "send"      # drawn: the detach key pressed again in the menu: send, detach, or close
# pass = "bell,notifications,clipboard,links"   # drawn: what of the output reaches the terminal
# alt_screen = false       # drawn: always draw on the alternate screen
# title = false            # drawn: set the window title to the session
# bell = true              # drawn: ring the bell once when another session comes to need you
# esc_aside = true         # drawn: Esc sets an open box aside; false sends it to the box's program
# assistant_accept = "F9"  # drawn: accept an assistant's suggestion (a function key, a Ctrl chord, or off)
# assistant_dismiss = "F10"   # drawn: dismiss it
# assistant_pause = "F12"  # drawn: pause and resume the session's assistants
# background_notify = false   # drawn: also send a desktop notification then
# filter_queries = false   # strip terminal queries from the output
# on_slow = "resync"       # resync, end, or retain when this terminal reads too slowly
# history = 10000          # rows of history to write before the screen (0: none)
# theme = "auto"           # drawn: the look of the bar, menus, and boxes: auto, dark, light, or mono
# colors = "auto"          # drawn: the colors this terminal shows: auto, truecolor, 256, 16, or mono
# glyphs = "unicode"       # drawn: unicode, ascii, or nerd (Nerd Font icons)
# motion = "auto"          # drawn: short movements of the view's own parts: auto or off
# prod_env = ["prod", "production"]   # drawn: values of a session's env meta key that mark production

[png]
# fonts = ["default"]
# font_size = 14
# theme = "default"
# scale = 1

[daemon]
# persist = false          # keep ended sessions across server restarts
# seal_key = ""            # an auditor's public key ('record keygen') or its file: every recording seals secrets to it
# record_secrets = ""      # the weakest secrets mode a recording may use: drop, mark, or seal
# record_input = false     # every cast recording records typed input
# keep_ended = "8h"        # remove ended sessions this long after they ended ("off": keep them until removed)
# record_max = "1G"        # end a recording that grows to this size, whoever started it ("off": no limit)
# record_quota = "8G"      # refuse new recordings while the recording directory holds this much ("off": no quota)

[client]
# allow_lower_server = false  # Windows: let an elevated wisp use a server that is not elevated
`

// configPath returns the config file to read and whether the user turned the file off (an empty --config or
// WISP_CONFIG).
func (a *app) configPath(cmd *cobra.Command) (path string, off bool) {
	if f := cmd.Root().PersistentFlags().Lookup("config"); f != nil && f.Changed {
		return a.configFile, a.configFile == ""
	}
	if v, ok := a.lookup(a.prefix + "CONFIG"); ok {
		return v, v == ""
	}
	return a.defaultConfigPath(), false
}

// defaultConfigPath is $XDG_CONFIG_HOME/wisp/config.toml (~/.config/wisp/config.toml), or %APPDATA%\wisp\config.toml
// on Windows.
func (a *app) defaultConfigPath() string {
	dir := endpoint.ConfigDir(a.name, a.getenv)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config.toml")
}

// config loads the config file once; a missing default file is an empty config.
func (a *app) config(cmd *cobra.Command) (*fileConfig, error) {
	if a.file != nil || a.fileErr != nil {
		return a.file, a.fileErr
	}
	path, off := a.configPath(cmd)
	explicit := path != a.defaultConfigPath()
	a.file, a.fileErr = loadConfig(path, off, explicit)
	return a.file, a.fileErr
}

func loadConfig(path string, off, explicit bool) (*fileConfig, error) {
	cfg := &fileConfig{Attach: attachConfig{History: defaultAttachHistory}}
	if off || path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) && !explicit {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the config file: %w", err)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o022 != 0 {
			return nil, fmt.Errorf("config file %s is writable by group or others; run chmod go-w on it", path)
		}
	}
	if err := cfg.parse(data); err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	cfg.source = path
	return cfg, nil
}

// parse decodes and checks the TOML; unknown keys and bad values fail with the key's name.
func (c *fileConfig) parse(data []byte) error {
	md, err := toml.Decode(string(data), c)
	if err != nil {
		return err
	}
	if und := md.Undecoded(); len(und) > 0 {
		var keys []string
		for _, k := range und {
			if len(k) >= 2 && k[0] == "alerts" {
				continue
			}
			keys = append(keys, k.String())
		}
		if len(keys) > 0 {
			return fmt.Errorf("unknown setting %s", strings.Join(keys, ", "))
		}
	}
	if c.Run.Size != "" {
		if _, _, err := parseSize(c.Run.Size); err != nil {
			return fmt.Errorf("run.size: %w", err)
		}
	}
	if c.Run.Scrollback != "" {
		if _, err := parseBytes(c.Run.Scrollback); err != nil {
			return fmt.Errorf("run.scrollback: %w", err)
		}
	}
	if c.Run.Colors != "" {
		if _, err := parseColors(c.Run.Colors); err != nil {
			return fmt.Errorf("run.colors: %w", err)
		}
	}
	for _, d := range []struct{ name, v string }{{"run.detached_idle", c.Run.DetachedIdle}, {"run.max_lifetime", c.Run.MaxLifetime}} {
		if d.v != "" {
			if _, err := parseDuration(d.v); err != nil {
				return fmt.Errorf("%s: %w", d.name, err)
			}
		}
	}
	if c.Daemon.KeepEnded != "" {
		if _, err := parseKeepEnded(c.Daemon.KeepEnded); err != nil {
			return fmt.Errorf("daemon.keep_ended: %w", err)
		}
	}
	for _, d := range []struct{ name, v string }{{"daemon.record_max", c.Daemon.RecordMax}, {"daemon.record_quota", c.Daemon.RecordQuota}} {
		if _, err := parseRecordSize(d.v); err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
	}
	if c.Attach.Key != "" {
		if _, err := parseEscapeKey(c.Attach.Key); err != nil {
			return fmt.Errorf("attach.key: %w", err)
		}
	}
	for _, k := range []struct{ name, v string }{{"attach.assistant_accept", c.Attach.AssistAccept},
		{"attach.assistant_dismiss", c.Attach.AssistDismiss}, {"attach.assistant_pause", c.Attach.AssistPause}} {
		if k.v != "" {
			if err := drawn.CheckAssistantKey(k.v); err != nil {
				return fmt.Errorf("%s: %w", k.name, err)
			}
		}
	}
	switch c.Attach.OnSlow {
	case "", string(api.OnSlowResync), string(api.OnSlowEnd), string(api.OnSlowRetain):
	default:
		return fmt.Errorf("attach.on_slow: must be resync, end, or retain")
	}
	if c.Attach.History < 0 || c.Attach.History > 100000 {
		return fmt.Errorf("attach.history: must be 0 to 100000")
	}
	names := make([]string, 0, len(c.Alerts))
	for name := range c.Alerts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		al, err := alertFromConfig(name, c.Alerts[name])
		if err != nil {
			return err
		}
		c.alerts = append(c.alerts, al)
	}
	return api.ValidateAlerts(c.alerts, "alerts", api.DefaultLimits())
}

func alertFromConfig(name string, v any) (api.Alert, error) {
	al := api.Alert{Name: name}
	switch t := v.(type) {
	case string:
		al.When.Text = t
	case map[string]any:
		var match string
		var regex, icase bool
		for k, x := range t {
			var ok bool
			switch k {
			case "match":
				match, ok = x.(string)
			case "regex":
				regex, ok = x.(bool)
			case "icase":
				icase, ok = x.(bool)
			default:
				return al, fmt.Errorf("alerts.%s: unknown key %q (match, regex, icase)", name, k)
			}
			if !ok {
				return al, fmt.Errorf("alerts.%s.%s has the wrong type", name, k)
			}
		}
		if match == "" {
			return al, fmt.Errorf("alerts.%s needs match", name)
		}
		if regex {
			al.When.Regex = match
		} else {
			al.When.Text = match
		}
		al.When.ICase = icase
	default:
		return al, fmt.Errorf("alerts.%s: expected a text or { match = ..., regex = ..., icase = ... }", name)
	}
	return al, nil
}

// setting returns the first non-empty of a flag value, an environment variable, and a config value: the documented
// precedence.
func setting(flagValue string, flagSet bool, envValue, fileValue string) string {
	switch {
	case flagSet:
		return flagValue
	case envValue != "":
		return envValue
	default:
		return fileValue
	}
}

func (a *app) configCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "show, create, edit, and validate the config file",
		Long: `The config file is TOML. It is read from --config PATH, else ` + a.prefix + `CONFIG (empty reads none), else
$XDG_CONFIG_HOME/` + a.name + `/config.toml (~/.config/` + a.name + `/config.toml; %APPDATA%\` + a.name + `\config.toml on Windows).
Command-line flags override environment variables, which override the file, which overrides the defaults.
Only the CLI reads the file. Every setting, as 'config init' writes them:

` + configTemplate,
		Args: noArgs,
	}
	var all bool
	path := &cobra.Command{
		Use:   "path",
		Short: "print the config file's path",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, off := a.configPath(cmd)
			if all {
				fmt.Fprintf(a.stdout, "%s\n", a.defaultConfigPath())
				if v, ok := a.lookup(a.prefix + "CONFIG"); ok {
					fmt.Fprintf(a.stdout, "%s (%sCONFIG)\n", v, a.prefix)
				}
				return nil
			}
			if off {
				return fail("no config file is read (the path is empty)")
			}
			fmt.Fprintln(a.stdout, p)
			return nil
		},
	}
	path.Flags().BoolVar(&all, "all", false, "print every location that is looked at")
	var jsonOut bool
	show := &cobra.Command{
		Use:   "show",
		Short: "print the settings in effect, with environment overrides",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.config(cmd)
			if err != nil {
				return err
			}
			eff := a.effectiveSettings(c)
			if jsonOut {
				return a.printJSON(eff)
			}
			keys := make([]string, 0, len(eff))
			for k := range eff {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(a.stdout, "%s = %v\n", k, eff[k])
			}
			return nil
		},
	}
	show.Flags().BoolVarP(&jsonOut, "json", "j", false, "print the settings as JSON")
	var yes bool
	initCmd := &cobra.Command{
		Use:     "init",
		Aliases: []string{"create"},
		Short:   "write a config file with every setting commented out",
		Args:    noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, off := a.configPath(cmd)
			if off || p == "" {
				return fail("no config path: set --config or %sCONFIG", a.prefix)
			}
			if _, err := os.Stat(p); err == nil {
				if !yes {
					return fail("%s exists; pass --yes to replace it (a backup is kept)", p)
				}
				backup := p + "." + time.Now().Format("20060102-150405") + ".bak"
				if err := os.Rename(p, backup); err != nil {
					return fail("backing up %s: %v", p, err)
				}
				fmt.Fprintf(a.stderr, "kept the old file as %s\n", backup)
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return fail("%v", err)
			}
			if err := os.WriteFile(p, []byte(configTemplate), 0o600); err != nil {
				return fail("%v", err)
			}
			fmt.Fprintln(a.stdout, p)
			return nil
		},
	}
	initCmd.Flags().BoolVarP(&yes, "yes", "y", false, "replace an existing file")
	var editor string
	edit := &cobra.Command{
		Use:   "edit",
		Short: "open the config file in an editor",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, off := a.configPath(cmd)
			if off || p == "" {
				return fail("no config file is read (the path is empty)")
			}
			if _, err := os.Stat(p); err != nil {
				return fail("%s does not exist; run '%s config init' first", p, a.name)
			}
			ed := a.editor(editor)
			if ed == "" {
				return fail("no editor found: set --editor, %sEDITOR, VISUAL, or EDITOR", a.prefix)
			}
			fields := strings.Fields(ed)
			c := exec.CommandContext(cmd.Context(), fields[0], append(fields[1:], p)...)
			c.Stdin, c.Stdout, c.Stderr = a.stdin, a.stdout, a.stderr
			if err := c.Run(); err != nil {
				return fail("the editor failed: %v", err)
			}
			return nil
		},
	}
	edit.Flags().StringVar(&editor, "editor", "", "the editor command to run")
	validate := &cobra.Command{
		Use:   "validate",
		Short: "check the config file without changing anything",
		Args:  noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, off := a.configPath(cmd)
			if off || p == "" {
				fmt.Fprintln(a.stdout, "no config file is read")
				return nil
			}
			c, err := loadConfig(p, false, true)
			if err != nil {
				return fail("%v", err)
			}
			fmt.Fprintf(a.stdout, "%s is valid\n", c.source)
			return nil
		},
	}
	cmd.AddCommand(path, show, initCmd, edit, validate)
	return cmd
}

// editor picks the editor: the flag, then WISP_EDITOR, VISUAL, EDITOR, then a platform fallback.
func (a *app) editor(flag string) string {
	for _, v := range []string{flag, a.env("EDITOR"), a.getenv("VISUAL"), a.getenv("EDITOR")} {
		if v != "" {
			return v
		}
	}
	if runtime.GOOS == "windows" {
		return "notepad.exe"
	}
	for _, c := range []string{"sensible-editor", "editor", "nano", "vim", "vi"} {
		if p, err := exec.LookPath(c); err == nil {
			return p
		}
	}
	return ""
}

// effectiveSettings lists the settings the CLI uses after the environment and the file, without command flags.
func (a *app) effectiveSettings(c *fileConfig) map[string]any {
	src := c.source
	if src == "" {
		src = "(none)"
	}
	size := setting("", false, a.env("SIZE"), c.Run.Size)
	if size == "" {
		size = fmt.Sprintf("%dx%d", api.DefaultCols, api.DefaultRows)
	}
	key := setting("", false, a.env("KEY"), c.Attach.Key)
	if key == "" {
		key = "^Q"
	}
	alerts := make([]string, 0, len(c.alerts))
	for _, al := range c.alerts {
		alerts = append(alerts, al.Name)
	}
	or := func(v, def string) string {
		if v == "" {
			return def
		}
		return v
	}
	orInt := func(v, def int) int {
		if v == 0 {
			return def
		}
		return v
	}
	orTrue := func(v *bool) bool { return v == nil || *v }
	fonts := strings.Join(c.PNG.Fonts, ",")
	t := a.target(false)
	return map[string]any{
		"file":                      src,
		"socket":                    t.Socket,
		"remote":                    t.Remote,
		"run.size":                  size,
		"run.scrollback":            setting("", false, a.env("SCROLLBACK"), c.Run.Scrollback),
		"run.detached_idle":         c.Run.DetachedIdle,
		"run.max_lifetime":          c.Run.MaxLifetime,
		"run.colors":                c.Run.Colors,
		"alerts":                    strings.Join(alerts, ","),
		"attach.key":                key,
		"attach.raw":                c.Attach.Raw,
		"attach.menu":               or(c.Attach.Menu, "session"),
		"attach.bar":                or(c.Attach.Bar, "auto"),
		"attach.bar_position":       or(c.Attach.BarPosition, "bottom"),
		"attach.double_tap":         or(c.Attach.DoubleTap, "send"),
		"attach.pass":               or(c.Attach.Pass, "bell,notifications,clipboard,links"),
		"attach.alt_screen":         c.Attach.AltScreen,
		"attach.title":              c.Attach.Title,
		"attach.bell":               orTrue(c.Attach.Bell),
		"attach.background_notify":  c.Attach.BgNotify,
		"attach.esc_aside":          orTrue(c.Attach.EscAside),
		"attach.assistant_accept":   or(c.Attach.AssistAccept, "F9"),
		"attach.assistant_dismiss":  or(c.Attach.AssistDismiss, "F10"),
		"attach.assistant_pause":    or(c.Attach.AssistPause, "F12"),
		"attach.filter_queries":     c.Attach.FilterQueries,
		"attach.on_slow":            or(c.Attach.OnSlow, "resync"),
		"attach.history":            c.Attach.History,
		"attach.theme":              or(c.Attach.Theme, "auto"),
		"attach.glyphs":             or(c.Attach.Glyphs, "unicode"),
		"attach.motion":             or(c.Attach.Motion, "auto"),
		"attach.colors":             or(c.Attach.Colors, "auto"),
		"attach.prod_env":           or(strings.Join(c.Attach.ProdEnv, ","), "prod,production"),
		"png.fonts":                 or(fonts, "default"),
		"png.font_size":             orInt(c.PNG.FontSize, 14),
		"png.theme":                 or(c.PNG.Theme, "default"),
		"png.scale":                 orInt(c.PNG.Scale, 1),
		"daemon.persist":            c.Daemon.Persist,
		"daemon.seal_key":           c.Daemon.SealKey,
		"daemon.record_secrets":     c.Daemon.RecordSecrets,
		"daemon.record_input":       c.Daemon.RecordInput,
		"daemon.keep_ended":         or(c.Daemon.KeepEnded, "8h"),
		"daemon.record_max":         or(c.Daemon.RecordMax, "1G"),
		"daemon.record_quota":       or(c.Daemon.RecordQuota, "8G"),
		"client.allow_lower_server": a.allowLowerServer(c),
	}
}

// allowLowerServer is the effective [client] allow_lower_server: the flag when given, else the file.
func (a *app) allowLowerServer(c *fileConfig) bool {
	if a.cmd != nil && a.cmd.Root().PersistentFlags().Changed("allow-lower-server") {
		return a.allowLower
	}
	return c.Client.AllowLowerServer
}
