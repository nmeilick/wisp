package holder

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// stateFile puts upgrade state into an unlinked temporary file: macOS has no memfd. Holders with NoDiskState never
// call it.
func stateFile(state []byte) (*os.File, error) {
	f, err := os.CreateTemp("", "wisp-holder-state-*")
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name())
	if _, err := f.Write(state); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// keepSelf copies the running binary aside: macOS has neither O_PATH nor fexecve, so the way back needs a path
// that a later update cannot replace. The copy is removed after the next successful restore.
func keepSelf() (*os.File, string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, "", err
	}
	src, err := os.Open(self)
	if err != nil {
		return nil, "", err
	}
	defer src.Close()
	dst := filepath.Join(os.TempDir(), fmt.Sprintf("wisp-holder-prev-%d-%d", os.Getpid(), time.Now().UnixNano()))
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return nil, "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(dst)
		return nil, "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(dst)
		return nil, "", err
	}
	return nil, dst, nil
}

func dropSelf(path string) {
	if path != "" {
		os.Remove(path)
	}
}

// exePathOf returns the path that execs the previous binary.
func exePathOf(ho *handoff) string { return ho.ExePath }
