//go:build !linux

// Command soak runs wisp's soak test, which needs Linux.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "soak: the soak test runs on Linux only")
	os.Exit(2)
}
