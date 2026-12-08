package wisp

import (
	"fmt"
	"os"

	"github.com/nmeilick/wisp/internal/entry"
)

// MainOption configures [Main].
type MainOption func(*mainConfig)

type mainConfig struct {
	prefix  string
	version string
}

// WithEnvPrefix sets the prefix of wisp's environment variables, the same prefix the host gives its manager's
// sessions (session.EnvConfig.Prefix); the default is "WISP_".
func WithEnvPrefix(prefix string) MainOption {
	return func(c *mainConfig) { c.prefix = prefix }
}

// WithVersion sets the host's software version, which holders report and self-upgrades log.
func WithVersion(v string) MainOption {
	return func(c *mainConfig) { c.version = v }
}

// Main runs the wisp role this process was started for, if any: a manager started by service.Ensure's launcher, or
// the holder of one session. A host calls it first thing in main (and in TestMain of test binaries that start wisp
// processes), with the same options every time. It returns false at once in an ordinary process; in a process
// started for a role it runs the role and exits, never returning.
//
// The roles are provided by the packages that implement them (package service and what it links in), so a host that
// starts such processes imports package service.
func Main(opts ...MainOption) bool {
	c := mainConfig{prefix: entry.DefaultPrefix}
	for _, o := range opts {
		o(&c)
	}
	env := entry.Env{Args: os.Args, Prefix: c.prefix, Version: c.version}
	run, ok := entry.Match(env)
	if !ok {
		if entry.Started(env) {
			fmt.Fprintln(os.Stderr, "wisp: this program was started for a wisp role it cannot run; it must import package service")
			os.Exit(2)
		}
		return false
	}
	os.Exit(run())
	return true
}
