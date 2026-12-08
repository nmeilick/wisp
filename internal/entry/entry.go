// Package entry connects wisp.Main to the packages that implement the roles a process can be started for. The root
// package cannot import them (they import it), so each role registers itself here when its package is linked in.
package entry

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
)

// DefaultPrefix starts every wisp environment variable unless the host chose another prefix.
const DefaultPrefix = "WISP_"

// Var returns the environment variable that marks a process started for a role by a launcher: the prefix plus
// "ENTRY". It holds a JSON [Request] and is removed from the environment before the role runs, so the role's own
// children never inherit it.
func Var(prefix string) string {
	if prefix == "" {
		prefix = DefaultPrefix
	}
	return prefix + "ENTRY"
}

// Role names.
const (
	RoleManager = "manager"
	RoleHolder  = "holder"
)

// Request tells a re-executed process which role to run and where.
type Request struct {
	Role string `json:"role"`
	// Dir, RuntimeDir, and StateDir are the realm's directories.
	Dir        string `json:"dir,omitzero"`
	RuntimeDir string `json:"runtime_dir,omitzero"`
	StateDir   string `json:"state_dir,omitzero"`
	// Args carries role-specific settings.
	Args json.RawMessage `json:"args,omitzero"`
}

// Encode returns the environment entry for r under the prefix.
func (r Request) Encode(prefix string) (string, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return Var(prefix) + "=" + string(b), nil
}

// FromEnv returns the request of a process a launcher started for a role. The role that takes it removes it from
// the environment (see Var).
func FromEnv(prefix string) (Request, bool, error) {
	name := Var(prefix)
	v, ok := os.LookupEnv(name)
	if !ok {
		return Request{}, false, nil
	}
	var r Request
	if err := json.Unmarshal([]byte(v), &r); err != nil {
		return Request{}, true, fmt.Errorf("decoding %s: %w", name, err)
	}
	return r, true, nil
}

// Env is what a role's matcher sees of the process.
type Env struct {
	// Args are the process's arguments (os.Args).
	Args []string
	// Prefix is the host's environment variable prefix.
	Prefix string
	// Version is the host's software version.
	Version string
}

// Matcher reports whether the process was started for its role, and if so returns the role's entry point, which
// runs the role and returns the exit code.
type Matcher func(env Env) (run func() int, ok bool)

// registry holds the matchers. Role packages write it from their initialization, and a program may replace the
// manager role from main before wisp.Main (service.RegisterManagerRole).
var registry = struct {
	sync.Mutex
	roles map[string]Matcher
}{roles: map[string]Matcher{}}

// Register makes a role runnable, replacing an earlier matcher of the role. Role packages call it from their
// initialization, and service.RegisterManagerRole from a program's main; it has no other effect.
func Register(role string, m Matcher) {
	registry.Lock()
	defer registry.Unlock()
	registry.roles[role] = m
}

// Match returns the entry point of the role the process was started for, if any linked package recognizes it.
func Match(env Env) (run func() int, ok bool) {
	registry.Lock()
	names := make([]string, 0, len(registry.roles))
	for n := range registry.roles {
		names = append(names, n)
	}
	slices.Sort(names)
	ms := make([]Matcher, len(names))
	for i, n := range names {
		ms[i] = registry.roles[n]
	}
	registry.Unlock()
	for _, m := range ms {
		if run, ok := m(env); ok {
			return run, true
		}
	}
	return nil, false
}

// Started reports whether the process looks started for some role, so wisp.Main can explain a missing role
// package instead of running the host's ordinary main.
func Started(env Env) bool {
	if _, ok := os.LookupEnv(Var(env.Prefix)); ok {
		return true
	}
	return len(env.Args) > 1 && strings.HasPrefix(env.Args[1], "__wisp-")
}
