package api

import "time"

// APIVersion is the major version in every URL ("/v1"). Within it, responses and frames only gain members, types, and
// enum values; requests are strict, and every request member added later is listed in [Features].
const APIVersion = "v1"

// ListenerKind says what a connection may do without a token.
type ListenerKind string

// Listener kinds.
const (
	// ListenerAmbient is the main local socket (or named pipe) with a same-user peer check: open sessions and starting
	// programs need no token.
	ListenerAmbient ListenerKind = "ambient"
	// ListenerToken is the token-only socket, a network listener, or the web login: nothing works without a token.
	ListenerToken ListenerKind = "token"
	// ListenerHost is a transport the embedding program provides and authenticates itself.
	ListenerHost ListenerKind = "host"
)

// Feature names. Discovery lists the ones a server supports; a client checks for a feature before it sends a request
// member or opens a stream that needs it. Names are dotted where they name a request member ("respawn.program") and
// plain where they name a capability.
const (
	FeatureLocks         = "locks"          // Spec.Lock, GroupSpec.Lock, token resources, roles
	FeatureNetwork       = "network"        // TCP listeners with TLS
	FeatureBridge        = "bridge"         // TransportBridge and the feed stream
	FeatureEvents        = "events"         // the events stream
	FeatureGroups        = "groups"         // group resources and topics streams
	FeatureRecording     = "recording"      // file recordings (cast)
	FeatureTrace         = "trace"          // RecordTrace recordings
	FeatureOver          = "over"           // Spec.Over boxes
	FeatureExtensions    = "extensions"     // GroupSpec.Extensions
	FeatureSelf          = "self"           // Policy.SelfMeta and the self endpoint
	FeatureHidden        = "hidden"         // hidden-input conditions and guards (not on Windows ConPTY)
	FeaturePersist       = "persist"        // ended sessions and recordings kept across restarts
	FeatureAssistant     = "assistant"      // Batch.Assistant, Policy.Assistant, SessionPatch.Paused, session suggestions
	FeatureAcquireColors = "acquire.colors" // AcquireOptions.Colors, Acquire.Colors, AttachOptions.Colors
)

// Discovery is the answer to GET /v1, which every listener serves without a token.
type Discovery struct {
	// Product is "wisp"; Version is the server's release.
	Product string `json:"product"`
	Version string `json:"version"`
	// API is APIVersion.
	API string `json:"api"`
	// Instance identifies the server instance: created at a clean start, kept across restarts that adopt the running
	// sessions. A new instance means every earlier ID, number, and cursor is void.
	Instance ID `json:"instance"`
	// Listener is the kind of listener this connection reached.
	Listener ListenerKind `json:"listener"`
	Features []string     `json:"features"`
	// Frames lists the optional frame types the server can send to clients that ask for them in Open.Frames or the
	// frames query parameter.
	Frames []string `json:"frames,omitzero"`
	Limits Limits   `json:"limits"`
}

// HasFeature reports whether the server listed the feature.
func (d Discovery) HasFeature(name string) bool {
	for _, f := range d.Features {
		if f == name {
			return true
		}
	}
	return false
}

// DaemonInfo is the answer to GET /v1/daemon: diagnostics of the managing process.
type DaemonInfo struct {
	PID      int       `json:"pid"`
	Started  time.Time `json:"started"`
	Version  string    `json:"version"`
	Instance ID        `json:"instance"`
	// Epoch counts manager generations within the instance; it grows with every adoption.
	Epoch    uint64        `json:"epoch"`
	Sessions SessionCounts `json:"sessions"`
	Streams  StreamCounts  `json:"streams"`
	Memory   MemoryInfo    `json:"memory"`
	// Stopping reports a shutdown in progress.
	Stopping bool `json:"stopping,omitzero"`
}

// SessionCounts counts sessions by state.
type SessionCounts struct {
	Pending int `json:"pending"`
	Running int `json:"running"`
	Ended   int `json:"ended"`
	Lost    int `json:"lost"`
}

// StreamCounts counts open streams and requests.
type StreamCounts struct {
	Attach   int `json:"attach"`
	Feed     int `json:"feed"`
	Lease    int `json:"lease"`
	Events   int `json:"events"`
	Topics   int `json:"topics"`
	Requests int `json:"requests"`
}

// MemoryInfo reports the memory budget for engines and scrollback.
type MemoryInfo struct {
	// Budget is the overall limit in bytes; zero when unlimited.
	Budget  int64 `json:"budget,omitzero"`
	Used    int64 `json:"used"`
	Trimmed int   `json:"trimmed,omitzero"` // sessions whose scrollback the budget lowered
	// Processes breaks Used down by process: the manager first (no Session), then every holder that answered, for
	// watching memory over time. Servers whose sessions run inside the manager list only the manager.
	Processes []ProcessMemory `json:"processes,omitzero"`
}

// ProcessMemory is the memory of one server process in bytes. Resident is what the process counts toward Used:
// the resident set where the system reports it, else for the manager what the Go runtime holds and for a holder
// 0. GoHeap is the Go heap in use, GoTotal everything the Go runtime holds from the system, and Engine the terminal
// engine's memory outside the Go heap (holders only). FDs counts the process's open file descriptors where the
// system lists them (Linux), else 0. Holders from before these figures report PID and FDs as 0.
type ProcessMemory struct {
	// Session is the session a holder runs; empty for the manager.
	Session  ID    `json:"session,omitzero"`
	PID      int   `json:"pid"`
	Resident int64 `json:"resident"`
	GoHeap   int64 `json:"go_heap"`
	GoTotal  int64 `json:"go_total"`
	Engine   int64 `json:"engine,omitzero"`
	FDs      int   `json:"fds,omitzero"`
}
