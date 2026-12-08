package api

// List answers are objects with one array member, so they can gain members later.

// SessionList is the answer to GET /v1/sessions.
type SessionList struct {
	Sessions []SessionInfo `json:"sessions"`
}

// GroupList is the answer to GET /v1/groups.
type GroupList struct {
	Groups []GroupInfo `json:"groups"`
}

// CommandList is the answer to GET .../commands.
type CommandList struct {
	Commands []Command `json:"commands"`
}

// AlertList is the answer to GET .../alerts.
type AlertList struct {
	Alerts []Alert `json:"alerts"`
}

// ClientList is the answer to GET .../clients.
type ClientList struct {
	Clients []ClientInfo `json:"clients"`
}

// TokenList is the answer to GET .../tokens.
type TokenList struct {
	Tokens []TokenInfo `json:"tokens"`
}

// SessionUpgrade is how one session's holder moved to the binary new holders start from (POST /v1/daemon/upgrade).
type SessionUpgrade struct {
	ID ID `json:"id"`
	// From and To are the holder's versions before and after; Method is the restore step that worked.
	From   string `json:"from,omitzero"`
	To     string `json:"to,omitzero"`
	Method string `json:"method,omitzero"`
	// Fallback reports that the new code failed to restore and the holder returned to its previous binary.
	Fallback bool `json:"fallback,omitzero"`
	// Error says why the upgrade did not happen or failed.
	Error    string   `json:"error,omitzero"`
	Duration Duration `json:"duration_ms,omitzero"`
}

// SessionUpgrades is the answer of POST /v1/daemon/upgrade.
type SessionUpgrades struct {
	Upgrades []SessionUpgrade `json:"upgrades"`
}

// ShutdownRequest is the body of POST /v1/daemon/shutdown on the standalone server.
type ShutdownRequest struct {
	// IfIdle refuses with busy when any session runs or any stream is open, atomically.
	IfIdle bool `json:"if_idle,omitzero"`
	// Stop ends every session; without it, holders keep their sessions and wait for the next manager.
	Stop bool `json:"stop,omitzero"`
}
