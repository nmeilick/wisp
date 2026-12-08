package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
)

// The CLI's own state: small files of this user only (0600 in a 0700 directory), never the server's. Each is
// read, changed, and written whole; two commands writing at once may lose one change, which costs a convenience,
// never a session.

// stateDir is $XDG_STATE_HOME/wisp (~/.local/state/wisp), or %LOCALAPPDATA%\wisp\cli on Windows; empty when unknown.
func (a *app) stateDir() string {
	if runtime.GOOS == "windows" {
		if d := a.getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, a.name, "cli")
		}
	}
	if d := a.getenv("XDG_STATE_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, a.name)
	}
	if h := a.getenv("HOME"); h != "" {
		return filepath.Join(h, ".local", "state", a.name)
	}
	return ""
}

// loadState reads the state file name into v; a missing or unreadable file leaves v as it is.
func (a *app) loadState(name string, v any) {
	dir := a.stateDir()
	if dir == "" {
		return
	}
	p := filepath.Join(dir, name)
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || (runtime.GOOS != "windows" && (!ownedByMe(st) || st.Mode().Perm()&0o077 != 0)) {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, v)
}

// saveState writes v as the state file name, readable by this user only.
func (a *app) saveState(name string, v any) error {
	dir := a.stateDir()
	if dir == "" {
		return errors.New("no state directory (HOME is not set)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, fs.ErrPermission) && runtime.GOOS != "windows" {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// targetKey names the server a command talks to, for the state kept per server.
func (t Target) key() string {
	switch {
	case t.Remote != "":
		return "remote:" + t.Remote
	case t.Socket != "":
		return "socket:" + t.Socket
	}
	return "default"
}

// lastDetached is the file of the sessions this user detached from, most recent first, per server.
const lastDetachedFile = "last-detached.json"

// maxLastDetached bounds the sessions remembered per server.
const maxLastDetached = 16

// rememberDetached puts id first in the server's list of detached sessions.
func (a *app) rememberDetached(id string) {
	if id == "" {
		return
	}
	m := map[string][]string{}
	a.loadState(lastDetachedFile, &m)
	key := a.where(false).key()
	list := slices.DeleteFunc(m[key], func(s string) bool { return s == id })
	list = append([]string{id}, list...)
	if len(list) > maxLastDetached {
		list = list[:maxLastDetached]
	}
	m[key] = list
	if err := a.saveState(lastDetachedFile, m); err != nil {
		a.log.Debug("remembering the detached session failed", "err", err)
	}
}

// detachedIDs lists the server's detached sessions, most recent first.
func (a *app) detachedIDs() []string {
	m := map[string][]string{}
	a.loadState(lastDetachedFile, &m)
	return m[a.where(false).key()]
}

// tokensFile is the token store: tokens this user's commands made for their own locked sessions, per server.
const tokensFile = "tokens.json"

// storedToken is one token of the store.
type storedToken struct {
	// Instance is the server instance the session lives on; a new instance has other sessions.
	Instance string    `json:"instance"`
	Session  string    `json:"session"`
	Token    string    `json:"token"`
	Added    time.Time `json:"added"`
}

// maxStoredTokens bounds the tokens kept per server, well under what one request may carry.
const maxStoredTokens = 8

// storedTokensFor returns the tokens kept for a local server; none for a remote one.
func (a *app) storedTokensFor(t Target) []string {
	if t.Remote != "" {
		return nil
	}
	m := map[string][]storedToken{}
	a.loadState(tokensFile, &m)
	var out []string
	for _, st := range m[t.key()] {
		out = append(out, st.Token)
	}
	return out
}

// storeToken keeps tok for the session and drops the server's tokens whose sessions are gone (keep says which are
// still there).
func (a *app) storeToken(instance, session, tok string, keep func(storedToken) bool) error {
	m := map[string][]storedToken{}
	a.loadState(tokensFile, &m)
	key := a.where(false).key()
	list := slices.DeleteFunc(m[key], func(t storedToken) bool { return t.Session == session || !keep(t) })
	list = append(list, storedToken{Instance: instance, Session: session, Token: tok, Added: time.Now().UTC()})
	if len(list) > maxStoredTokens {
		list = list[len(list)-maxStoredTokens:]
	}
	m[key] = list
	return a.saveState(tokensFile, m)
}

// managersFile is the registry of managers this user started on explicit sockets, for 'daemon stop --all'.
const managersFile = "managers.json"

// registerManager adds a manager's socket to the registry.
func (a *app) registerManager(socket string) {
	var list []string
	a.loadState(managersFile, &list)
	if !slices.Contains(list, socket) {
		list = append(list, socket)
	}
	if err := a.saveState(managersFile, list); err != nil {
		a.log.Debug("registering the manager failed", "err", err)
	}
}

// managers lists the registered sockets.
func (a *app) managers() []string {
	var list []string
	a.loadState(managersFile, &list)
	return list
}

// forgetManagers drops sockets from the registry.
func (a *app) forgetManagers(gone []string) {
	if len(gone) == 0 {
		return
	}
	list := slices.DeleteFunc(a.managers(), func(s string) bool { return slices.Contains(gone, s) })
	_ = a.saveState(managersFile, list)
}

// keepToken puts a token this command made into the token store, and drops the server's stored tokens whose
// sessions are gone; it reports whether the token was kept.
func (a *app) keepToken(ctx context.Context, svc wisp.Service, id api.ID, tok string) bool {
	if a.where(false).Remote != "" {
		return false
	}
	instance := ""
	if info, err := svc.Daemon(ctx); err == nil {
		instance = string(info.Instance)
	}
	keep := func(t storedToken) bool {
		_, err := svc.Session(api.ID(t.Session)).Status(ctx)
		e := api.AsError(err)
		return err == nil || e == nil || (e.Code != api.CodeNoSession && e.Class != api.ClassUnauthorized)
	}
	if err := a.storeToken(instance, string(id), tok, keep); err != nil {
		a.log.Debug("keeping the token failed", "err", err)
		return false
	}
	return true
}
