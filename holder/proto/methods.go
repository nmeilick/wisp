package proto

import (
	"time"

	"github.com/nmeilick/wisp/api"
)

// Call methods. Each wisp.Session method that answers once is a call whose arguments and result are the method's
// api types as JSON; Attach, Feed, and Lease are stream connections instead.
const (
	MethodStatus          = "status"           // no args; api.SessionInfo
	MethodPatch           = "patch"            // api.SessionPatch; api.SessionInfo
	MethodScreen          = "screen"           // api.ViewSpec; api.Screen
	MethodWait            = "wait"             // api.Until; api.WaitResult
	MethodInput           = "input"            // api.Batch; api.InputResult
	MethodResize          = "resize"           // Size; no result
	MethodStop            = "stop"             // StopArgs; no result
	MethodRespawn         = "respawn"          // api.RespawnOptions; api.SessionInfo
	MethodRemove          = "remove"           // api.RemoveOptions; no result
	MethodAck             = "ack"              // api.Ack; api.SessionInfo
	MethodCommands        = "commands"         // api.CommandsQuery; []api.Command
	MethodAlerts          = "alerts"           // no args; []api.Alert
	MethodPutAlert        = "put_alert"        // api.Alert; no result
	MethodDeleteAlert     = "delete_alert"     // Name; no result
	MethodRecording       = "recording"        // no args; api.Recording
	MethodStartRecording  = "start_recording"  // api.RecordingSpec; api.Recording
	MethodMarkRecording   = "mark_recording"   // api.MarkRequest; no result
	MethodRotateRecording = "rotate_recording" // no args; api.Recording
	MethodStopRecording   = "stop_recording"   // no args; api.Recording
	MethodClients         = "clients"          // no args; []api.ClientInfo
	MethodDetach          = "detach"           // Client; no result

	// MethodUpgrade asks the holder to replace its code (Linux and macOS): UpgradeArgs. On success the holder hands
	// its state over (KindState, StateEnd), execs, and the reply never comes; the new image reports the outcome in
	// the welcome of the next hello.
	MethodUpgrade = "upgrade"

	// MethodKeepLock hands the holder its session's lock (LockArgs), so it checks the tokens of streams and a
	// restarted manager re-learns the lock from the welcome; no result.
	MethodKeepLock = "keep_lock"
	// MethodRevoke ends one client's stream with end reason revoked (Client); no result.
	MethodRevoke = "revoke"
	// MethodBoxes tells the session whether a box is shown over it or starting (BoxesArgs), so a writer that requires
	// no boxes is refused at once with taking the role; no result.
	MethodBoxes = "boxes"
	// MethodMemory reports the holder's memory; no args; Memory.
	MethodMemory = "memory"
	// MethodCompact returns the terminal engine's memory to the system, optionally lowering the scrollback
	// (CompactArgs); Memory after.
	MethodCompact = "compact"
	// MethodRecordPolicy hands the holder the recording policy of the manager that adopted it (RecordPolicyArgs);
	// the holder holds its own to it (api.RecordPolicy.Raise) and answers with the policy it keeps.
	// Holders from before this call answer no_route.
	MethodRecordPolicy = "record_policy"
)

// RecordPolicyArgs carry a recording policy: the manager's floor in a MethodRecordPolicy call, and in its answer
// the policy the holder keeps.
type RecordPolicyArgs struct {
	Floor api.RecordPolicy `json:"floor,omitzero"`
}

// Lock is a session's lock as the holder keeps it: the object whose tokens decide access (the session or its group)
// and the tokens, as hashes only.
type Lock struct {
	Kind   string      `json:"kind"`
	Name   string      `json:"name,omitzero"`
	Tokens []LockToken `json:"tokens"`
	// SuggestMeta is the meta allowlist of suggest tokens; absent means the default.
	SuggestMeta []string `json:"suggest_meta,omitzero"`
	// Revision grows with every change of the lock (access.Lock.Revision); absent means unknown.
	Revision uint64 `json:"revision,omitzero"`
}

// LockToken is one token of a Lock.
type LockToken struct {
	Label   string    `json:"label,omitzero"`
	Role    api.Role  `json:"role"`
	SHA256  string    `json:"sha256"`
	Created time.Time `json:"created,omitzero"`
	Expires time.Time `json:"expires,omitzero"`
}

// LockArgs are the arguments of MethodKeepLock; a nil Lock means the session is open.
type LockArgs struct {
	Lock *Lock `json:"lock,omitzero"`
}

// Memory is a holder's memory in bytes. Resident is the process's resident set as the system reports it (0 when it
// cannot); GoHeap is the Go heap in use and GoTotal everything the Go runtime holds from the system; Engine is the
// terminal engine's memory, which lives outside the Go heap. PID is the holder's process id and FDs its open file
// descriptors (0 where the system does not list them).
type Memory struct {
	PID      int   `json:"pid,omitzero"`
	FDs      int   `json:"fds,omitzero"`
	Resident int64 `json:"resident"`
	GoHeap   int64 `json:"go_heap"`
	GoTotal  int64 `json:"go_total"`
	Engine   int64 `json:"engine"`
}

// CompactArgs are the arguments of MethodCompact. Scrollback, above zero, lowers the history to that many bytes.
type CompactArgs struct {
	Scrollback int64 `json:"scrollback,omitzero"`
}

// Size are the arguments of MethodResize.
type Size struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

// StopArgs are the arguments of MethodStop. EndedBy, when set, is the end cause the exit reports (replace,
// shutdown); empty means a stop request.
type StopArgs struct {
	api.StopOptions
	EndedBy api.EndedBy `json:"ended_by,omitzero"`
}

// Name are the arguments of MethodDeleteAlert.
type Name struct {
	Name string `json:"name"`
}

// Client are the arguments of MethodDetach.
type Client struct {
	Client api.ID `json:"client"`
}

// BoxesArgs are the arguments of MethodBoxes.
type BoxesArgs struct {
	Boxed bool `json:"boxed,omitzero"`
}

// UpgradeArgs are the arguments of MethodUpgrade.
type UpgradeArgs struct {
	// Path is the binary to switch to. The manager chose and verified it.
	Path string `json:"path"`
}
