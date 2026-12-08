package session

import (
	"os"
	"runtime"
	"slices"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// baseVars are the variables copied into a program's environment when the host configures no base environment.
var baseVars = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "LANG", "LANGUAGE", "TZ", "TMPDIR"}

// windowsVars are the system variables Windows programs need to start at all.
var windowsVars = []string{"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "USERPROFILE", "USERNAME",
	"TEMP", "TMP", "APPDATA", "LOCALAPPDATA", "ProgramData", "ProgramFiles", "ProgramFiles(x86)", "HOMEDRIVE",
	"HOMEPATH", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS"}

// credentialWords mark wisp's own credential variables: any variable with the prefix whose name holds one of them.
var credentialWords = []string{"TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "AUTH"}

func defaultBase() []string {
	var env []string
	names := baseVars
	if runtime.GOOS == "windows" {
		names = append(slices.Clip(names), windowsVars...)
	}
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if slices.ContainsFunc(names, func(n string) bool { return envNameEqual(n, name) }) ||
			strings.HasPrefix(name, "LC_") {
			env = append(env, kv)
		}
	}
	return env
}

// envNameEqual compares variable names as the platform does: case-insensitively on Windows.
func envNameEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// programEnv builds a program's environment: the base, the inherited environment when the program asks for it,
// the program's own entries, without wisp's credentials, with TERM and the session identity variable last.
func programEnv(c EnvConfig, p api.Program, id api.ID) []string {
	var layers [][]string
	if c.Base != nil {
		layers = append(layers, c.Base)
	} else {
		layers = append(layers, defaultBase())
	}
	if p.InheritEnv {
		inherited := c.Inherited
		if inherited == nil {
			inherited = os.Environ()
		}
		layers = append(layers, ScrubEnv(inherited, c.Prefix))
	}
	layers = append(layers, p.Env)
	set := map[string]int{}
	var env []string
	put := func(kv string) {
		name, _, _ := strings.Cut(kv, "=")
		key := name
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(name)
		}
		if i, ok := set[key]; ok {
			env[i] = kv
			return
		}
		set[key] = len(env)
		env = append(env, kv)
	}
	for _, l := range layers {
		for _, kv := range l {
			if strings.IndexByte(kv, '=') > 0 {
				put(kv)
			}
		}
	}
	out := env[:0]
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !stripped(c, name) {
			out = append(out, kv)
		}
	}
	env = out
	set = map[string]int{}
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		set[name] = i
	}
	put("TERM=" + c.Term)
	if !c.NoSessionVar {
		put(c.Prefix + "SESSION=" + string(id))
	}
	return env
}

// stripped reports whether a variable must not reach programs.
func stripped(c EnvConfig, name string) bool {
	if slices.ContainsFunc(c.Strip, func(s string) bool { return envNameEqual(s, name) }) {
		return true
	}
	upper := strings.ToUpper(name)
	if !strings.HasPrefix(upper, strings.ToUpper(c.Prefix)) {
		return false
	}
	rest := upper[len(c.Prefix):]
	for _, w := range credentialWords {
		if strings.Contains(rest, w) {
			return true
		}
	}
	return false
}

// ScrubEnv returns env without wisp's credential variables: those with the prefix (empty means DefaultEnvPrefix)
// whose name holds TOKEN, SECRET, PASSWORD, CREDENTIAL, or AUTH, and the prefix's SELF variable, which carries a
// session's self credential. Processes wisp starts (a re-executed manager, holders, inheriting programs) get their
// environment through it, so a credential of the process that started them never travels along.
func ScrubEnv(env []string, prefix string) []string {
	if prefix == "" {
		prefix = DefaultEnvPrefix
	}
	c := EnvConfig{Prefix: prefix}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if stripped(c, name) || envNameEqual(name, prefix+"SELF") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
