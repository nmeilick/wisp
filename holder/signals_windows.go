package holder

import (
	"os"

	"golang.org/x/sys/windows"
)

// signals is empty on Windows: a holder runs detached from any console.
type signals struct{}

func handleSignals() *signals { return nil }

func (*signals) terminate() <-chan struct{} { return nil }

// detachStdout points standard output at the null device.
func detachStdout() {
	f, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	old := os.Stdout
	windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, windows.Handle(f.Fd()))
	os.Stdout = f
	old.Close()
}
