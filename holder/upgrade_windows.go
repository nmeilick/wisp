package holder

import "context"

// Windows holders keep their code until their session is restarted: a ConPTY cannot move to another image.
const upgradeSupported = false

// upgradeState is empty on Windows.
//
//lint:ignore U1000 kept so Holder has the same fields on every platform
type upgradeState struct{}

func (h *Holder) upgrade(context.Context, *ctlConn, string) error {
	return errUnsupported("holders on Windows keep their code until the session restarts")
}

func (h *Holder) restoreFrom(*ctlConn) error { return nil }

func resumeMain(context.Context, MainConfig, []string, int, *signals) error {
	return errUnsupported("holders on Windows cannot resume after exec")
}
