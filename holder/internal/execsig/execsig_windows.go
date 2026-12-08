// Package execsig catches the termination signals of a holder image that a self-upgrade started. Holders on
// Windows never upgrade, so it does nothing there.
package execsig

// Arg and Resume are the arguments that start a resumed holder: os.Args[1] and os.Args[2].
const (
	Arg    = "__wisp-holder"
	Resume = "resume"
)

// Take reports false: nothing is caught on Windows.
func Take() bool { return false }
