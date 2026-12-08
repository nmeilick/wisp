package service

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// pinBinary pins the binary at path, or this program's own when path is empty. macOS cannot run an open file, so
// the realm's runtime directory gets a hard link to the binary, or a private copy when the binary lies on another
// volume. A holder started from it finds its own binary there when it upgrades later, also under another manager,
// so the file stays when the pin is released; its name follows the binary's identity (device, inode, size, and
// modification time), so the next manager running the same binary uses the same file. prunePins removes those no
// holder runs from.
func pinBinary(path, runtimeDir string) (*pinnedExe, error) {
	var err error
	if path == "" {
		path, err = os.Executable()
	}
	if err == nil {
		// A link to a symbolic link would not keep the binary.
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return nil, err
	}
	if runtimeDir == "" {
		return nil, errors.New("service: no runtime directory to pin the holder binary in")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("service: no file identity to pin the holder binary by")
	}
	dst := filepath.Join(runtimeDir, fmt.Sprintf("%s%x-%x-%x-%x", pinPrefix, st.Dev, st.Ino, fi.Size(),
		fi.ModTime().UnixNano()))
	if _, err := os.Lstat(dst); err != nil {
		if err := os.Link(path, dst); err != nil {
			// A copy appears under its name only once complete, so a crash never leaves half a binary to reuse.
			var tag [4]byte
			_, _ = rand.Read(tag[:])
			tmp := fmt.Sprintf("%s.%x.tmp", dst, tag)
			if err := copyFile(path, tmp); err != nil {
				os.Remove(tmp)
				return nil, err
			}
			if err := os.Rename(tmp, dst); err != nil {
				os.Remove(tmp)
				return nil, err
			}
		}
	}
	return &pinnedExe{path: dst, release: func() {}}, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
