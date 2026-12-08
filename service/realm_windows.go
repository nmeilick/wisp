package service

import (
	"errors"
	"io/fs"
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// lockFile takes an exclusive LockFileEx lock without waiting; false means another handle holds it.
func lockFile(f *os.File) (bool, error) {
	var ol windows.Overlapped
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, windows.ERROR_LOCK_VIOLATION), errors.Is(err, windows.ERROR_IO_PENDING):
		return false, nil
	default:
		return false, err
	}
}

// unlockFile releases a lock lockFile took at once; closing the handle alone may leave it held for a while.
func unlockFile(f *os.File) error {
	var ol windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
}

// checkPrivate relies on %LOCALAPPDATA%, which is private to the user; the named pipes carry their own DACLs.
func checkPrivate(string, fs.FileInfo) error { return nil }

// userTag names the current user in pipe names: the user's SID without dashes, or "user" when it cannot be read.
func userTag() string {
	tok := windows.GetCurrentProcessToken()
	u, err := tok.GetTokenUser()
	if err != nil {
		return "user"
	}
	return strings.ReplaceAll(strings.ToLower(u.User.Sid.String()), "-", "")
}
