package persist_test

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// checkPrivate checks that the file's access list is protected from inheritance and names only the user, SYSTEM,
// and administrators.
func checkPrivate(t *testing.T, _, file string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(file, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// The flags after "D:" must include P (protected); Windows may add AI (auto-inherited).
	want := "(A;;FA;;;SY)(A;;FA;;;BA)(A;;FA;;;" + u.User.Sid.String() + ")"
	got := sd.String()
	flags, aces, _ := strings.Cut(got, "(")
	if !strings.HasPrefix(flags, "D:") || !strings.Contains(flags, "P") || !strings.EqualFold("("+aces, want) {
		t.Errorf("access list %s, want D:P%s", got, want)
	}
}
