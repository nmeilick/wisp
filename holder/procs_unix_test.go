//go:build linux || darwin

package holder_test

import (
	"os/exec"
	"testing"
)

// startManagerProcess starts the manager process and returns a function that kills it with SIGKILL.
func startManagerProcess(t *testing.T, cmd *exec.Cmd) func() {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return func() { cmd.Process.Kill() }
}
