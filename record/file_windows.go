//go:build windows

package record

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// openNoBlock is zero: Windows has no FIFOs at a file path.
const openNoBlock = 0

// makePrivate replaces the file's inherited access list with one that grants access only to this user, SYSTEM, and
// administrators: recordings capture everything typed into a session. It goes by name because os.File handles lack
// the WRITE_DAC right; the owner always holds that right on the file itself. A file swapped in at the name meanwhile
// is changed only if it is the user's own, since only its owner may rewrite its access list.
func makePrivate(_ *os.File, path string) error {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("current user: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + u.User.Sid.String() + ")")
	if err != nil {
		return fmt.Errorf("security descriptor: %w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("access list: %w", err)
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// ownedByUser reports whether this process's user owns the open file.
func ownedByUser(f *os.File, _ os.FileInfo) bool {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	return err == nil && owner != nil && owner.Equals(u.User.Sid)
}
