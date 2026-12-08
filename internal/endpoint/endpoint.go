// Package endpoint holds the rules by which the wisp command picks its server, shared by the command-line interface,
// cmd/wisp, and service.UserTarget so that they cannot drift apart.
package endpoint

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/remote"
)

// FromEnv returns the explicit server that the environment names: the socket (or named pipe) in SOCKET, else the
// remote reference in REMOTE. env reads a variable by its name without the prefix, such as "SOCKET". Both empty
// means the default realm's endpoint.
func FromEnv(env func(name string) string) (socket, ref string) {
	if socket = env("SOCKET"); socket != "" {
		return socket, ""
	}
	return "", env("REMOTE")
}

// Tokens returns the tokens that the environment holds: TOKEN, then the tokens in TOKENS, which are separated by
// spaces, commas, tabs, or line breaks.
func Tokens(env func(name string) string) []string {
	var out []string
	if tok := env("TOKEN"); tok != "" {
		out = append(out, tok)
	}
	return append(out, strings.FieldsFunc(env("TOKENS"), func(r rune) bool {
		return r == ' ' || r == ',' || r == '\t' || r == '\n'
	})...)
}

// Target returns the client target of an explicit server. A remote reference wins over a socket: a name from the
// wisp command's remotes list (with or without "@"), or a URL, resolved through that list (RemotesPath) with its pin
// and token. A socket is a named pipe on Windows and a unix socket elsewhere. At least one of socket and ref must be
// set. getenv reads variables by their full names, such as HOME.
func Target(socket, ref string, getenv func(name string) string) (client.Target, error) {
	if ref == "" {
		if runtime.GOOS == "windows" {
			return client.Target{Pipe: socket}, nil
		}
		return client.Target{Unix: socket}, nil
	}
	path, err := RemotesPath("wisp", getenv)
	if err != nil {
		return client.Target{}, err
	}
	st, err := remote.Load(path)
	if err != nil {
		return client.Target{}, err
	}
	if _, isRef := remote.ParseRef(ref); !isRef && !strings.Contains(ref, "://") {
		ref = "@" + ref
	}
	return st.Target(ref)
}

// ConfigDir is the configuration directory of the command named app: $XDG_CONFIG_HOME/app (~/.config/app), or
// %APPDATA%\app on Windows. It is empty when the environment names no such place.
func ConfigDir(app string, getenv func(name string) string) string {
	if runtime.GOOS == "windows" {
		if d := getenv("APPDATA"); d != "" {
			return filepath.Join(d, app)
		}
	}
	if d := getenv("XDG_CONFIG_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, app)
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, ".config", app)
	}
	if runtime.GOOS == "windows" {
		if h := getenv("USERPROFILE"); h != "" {
			return filepath.Join(h, "AppData", "Roaming", app)
		}
	}
	return ""
}

// RemotesPath is where the command named app keeps its remotes list: in ConfigDir, beside the default config file,
// so both share one directory on every system. On macOS, a list that an earlier version kept in
// ~/Library/Application Support is used while the new place has none.
func RemotesPath(app string, getenv func(name string) string) (string, error) {
	dir := ConfigDir(app, getenv)
	if dir == "" {
		return "", errors.New("no configuration directory for the remotes list: set HOME")
	}
	path := filepath.Join(dir, remote.FileName)
	if _, err := os.Stat(path); runtime.GOOS == "darwin" && errors.Is(err, fs.ErrNotExist) {
		if h := getenv("HOME"); h != "" {
			old := filepath.Join(h, "Library", "Application Support", app, remote.FileName)
			if _, err := os.Stat(old); err == nil {
				return old, nil
			}
		}
	}
	return path, nil
}
