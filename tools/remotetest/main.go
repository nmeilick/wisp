// Command remotetest cross-compiles the test binaries of every Go module in the repository, runs them on a remote
// machine or VM, and prints a pass/fail summary per package.
//
// Usage:
//
//	go run ./tools/remotetest -target linux [-pkg ./term,./vt/...] [-run TestWait] [-parallel 16] [-keep] [-force]
//
// Targets are linux (a linux/amd64 host), windows (a Windows VM reached through the Linux host), macos (a macOS VM
// reached through the Linux host, started on demand), and all (the three in turn). The hosts come from the environment
// or the git-ignored .env file at the repository root; README.md in this directory lists the variables. Packages whose test binary, test data, and filters are unchanged since their last
// passing run on the same target are skipped unless -force is given.
//
// The same program, cross-compiled for the target, runs there as the agent ("remotetest agent -manifest FILE") that
// executes the test binaries in parallel and streams one JSON result per package back over SSH.
package main

import (
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "agent" {
		os.Exit(agentMain(os.Args[2:]))
	}
	os.Exit(runMain(os.Args[1:]))
}
