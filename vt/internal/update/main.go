// Command update translates a libghostty-vt release into the vt module; it is
// what `make vt-update V=X.Y.Z` runs. It hands over to scripts/update.sh,
// which holds the pipeline; run it from the vt module directory.
//
//	go run ./internal/update X.Y.Z
package main

import (
	"fmt"
	"os"
	"os/exec"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: go run ./internal/update X.Y.Z")
		os.Exit(2)
	}
	cmd := exec.Command("bash", "scripts/update.sh", os.Args[1])
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			os.Exit(ee.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "update:", err)
		os.Exit(1)
	}
}
