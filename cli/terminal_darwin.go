package cli

import "golang.org/x/sys/unix"

const (
	ioctlGetTermios = unix.TIOCGETA
	ioctlSetTermios = unix.TIOCSETA
)

// waitReadable waits until fd or wake can be read; it reports which. macOS's poll does not take terminal devices,
// so this uses select.
func waitReadable(fd, wake int) (fdReady, wakeReady bool, err error) {
	var set unix.FdSet
	set.Zero()
	set.Set(fd)
	set.Set(wake)
	if _, err := unix.Select(max(fd, wake)+1, &set, nil, nil, nil); err != nil {
		return false, false, err
	}
	return set.IsSet(fd), set.IsSet(wake), nil
}
