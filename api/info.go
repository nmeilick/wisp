package api

import "time"

// Section names one part of the session object. Change events name the sections that changed, and each named
// section replaces the client's copy entirely.
type Section string

// Sections.
const (
	SectionTop       Section = "top"       // the top-level members: id, number, name, group, member, locked, meta, created
	SectionProcess   Section = "process"   // SessionInfo.Process
	SectionTerminal  Section = "terminal"  // SessionInfo.Terminal
	SectionActivity  Section = "activity"  // SessionInfo.Activity
	SectionAttention Section = "attention" // SessionInfo.Attention
	SectionRecording Section = "recording" // SessionInfo.Recording
	SectionShell     Section = "shell"     // SessionInfo.Shell
	SectionPolicy    Section = "policy"    // SessionInfo.Policy
	SectionClients   Section = "clients"   // SessionInfo.Clients
	SectionOver      Section = "over"      // SessionInfo.Over
)

// Sections returns every section, in the order of the session object.
func Sections() []Section {
	return []Section{SectionTop, SectionProcess, SectionTerminal, SectionActivity, SectionAttention, SectionRecording,
		SectionShell, SectionPolicy, SectionClients, SectionOver}
}

// Valid reports whether s is a known section.
func (s Section) Valid() bool {
	for _, k := range Sections() {
		if s == k {
			return true
		}
	}
	return false
}

// SessionInfo is the session object. Its members are facts that change only when something happens; durations
// such as idle time are derived by clients from the timestamps. A full status has every section; an event carries
// the top-level members plus the sections it names, and leaves the other section pointers nil.
type SessionInfo struct {
	ID     ID     `json:"id"`
	Number int    `json:"number,omitzero"`
	Name   string `json:"name,omitzero"`
	Group  string `json:"group,omitzero"`
	Member string `json:"member,omitzero"`
	// Locked reports a locked session. A client without its token sees only id, name, and locked.
	Locked  bool              `json:"locked,omitzero"`
	Meta    map[string]string `json:"meta,omitzero"`
	Created time.Time         `json:"created,omitzero"`

	Process   *ProcessInfo   `json:"process,omitzero"`
	Terminal  *TerminalInfo  `json:"terminal,omitzero"`
	Activity  *ActivityInfo  `json:"activity,omitzero"`
	Attention *AttentionInfo `json:"attention,omitzero"`
	Recording *RecordingInfo `json:"recording,omitzero"`
	Shell     *ShellInfo     `json:"shell,omitzero"`
	Policy    *PolicyInfo    `json:"policy,omitzero"`
	Clients   *ClientsInfo   `json:"clients,omitzero"`
	Over      *OverInfo      `json:"over,omitzero"`
}

// State is a session's life-cycle state.
type State string

// Session states.
const (
	StatePending State = "pending" // a lease or bridge waiting for its stream (at most 5 s)
	StateRunning State = "running"
	StateEnded   State = "ended"
	StateLost    State = "lost" // the holder died without reporting an end (Exit.EndedBy lost)
)

// EndedBy says what ended a program other than its own exit.
type EndedBy string

// End causes; the zero value is a natural exit.
const (
	EndedByStop      EndedBy = "stop"       // a stop request
	EndedByShutdown  EndedBy = "shutdown"   // the server shut down with stop-on-shutdown
	EndedByLease     EndedBy = "lease"      // its end-on-close stream closed or missed heartbeats
	EndedByIdle      EndedBy = "idle"       // SessionLimits.Idle passed
	EndedByLifetime  EndedBy = "lifetime"   // SessionLimits.Lifetime passed
	EndedByUnseen    EndedBy = "unseen"     // a box nobody saw for OverSpec.Unseen
	EndedByUnder     EndedBy = "under"      // a box whose underlying session ended
	EndedByFeedClose EndedBy = "feed_close" // a bridge whose feed ended
	EndedByReplace   EndedBy = "replace"    // replaced by a start with IfExistsReplace
	EndedByLost      EndedBy = "lost"       // the holder died; the manager keeps the last known screen
	// EndedByInternal: the session's own code failed (a Go panic in its goroutines); its program was killed and
	// its streams ended, while the process and the other sessions kept running.
	EndedByInternal EndedBy = "internal_error"
)

// EndedBys returns every end cause, the closed set an Exit.EndedBy takes (besides the zero natural exit).
func EndedBys() []EndedBy {
	return []EndedBy{EndedByStop, EndedByShutdown, EndedByLease, EndedByIdle, EndedByLifetime, EndedByUnseen,
		EndedByUnder, EndedByFeedClose, EndedByReplace, EndedByLost, EndedByInternal}
}

// Valid reports whether e is a known end cause or the zero natural exit.
func (e EndedBy) Valid() bool {
	if e == "" {
		return true
	}
	for _, k := range EndedBys() {
		if e == k {
			return true
		}
	}
	return false
}

// ProcessInfo is the process section.
type ProcessInfo struct {
	State     State     `json:"state"`
	Transport Transport `json:"transport"`
	PID       int       `json:"pid,omitzero"`
	Argv      []string  `json:"argv"`
	// Dir is the directory the program started in.
	Dir     string    `json:"dir,omitzero"`
	Started time.Time `json:"started,omitzero"`
	Ended   time.Time `json:"ended,omitzero"`
	Exit    *Exit     `json:"exit,omitzero"`
	// Foreground is the terminal's foreground process group, sampled when it changes.
	Foreground *Foreground `json:"foreground,omitzero"`
	// TTY holds the terminal's line discipline flags.
	TTY *TTY `json:"tty,omitzero"`
}

// Exit is how a program ended.
type Exit struct {
	// Code is the exit code; nil when a signal ended the program.
	Code *int `json:"code,omitzero"`
	// Signal names the signal that ended the program, such as "SIGTERM".
	Signal  string  `json:"signal,omitzero"`
	EndedBy EndedBy `json:"ended_by,omitzero"`
	// AltScreen reports that the program ended while its alternate screen showed.
	AltScreen bool `json:"alt_screen,omitzero"`
}

// Foreground is a terminal's foreground process group.
type Foreground struct {
	Pgid int    `json:"pgid,omitzero"`
	Name string `json:"name,omitzero"`
}

// TTY holds a terminal's line discipline flags.
type TTY struct {
	Canonical bool `json:"canonical"`
	Echo      bool `json:"echo"`
}

// WorkDir is a working directory a program reported (OSC 7).
type WorkDir struct {
	Path string `json:"path"`
	Host string `json:"host,omitzero"`
}

// TerminalInfo is the terminal section.
type TerminalInfo struct {
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
	Title string `json:"title,omitzero"`
	// Dir is the working directory the program last reported.
	Dir       *WorkDir `json:"dir,omitzero"`
	AltScreen bool     `json:"alt_screen,omitzero"`
	// HiddenInput reports a terminal reading without echo; nil when the platform cannot tell.
	HiddenInput *bool `json:"hidden_input,omitzero"`
	Modes       Modes `json:"modes"`
	// History is the number of rows in the scrollback.
	History int64 `json:"history"`
	// HistoryTrimmed reports that the memory budget lowered the scrollback.
	HistoryTrimmed bool    `json:"history_trimmed,omitzero"`
	Colors         *Colors `json:"colors,omitzero"`
}

// Modes are the terminal modes clients care about. Attach streams send them inline as mode frames.
type Modes struct {
	BracketedPaste bool `json:"bracketed_paste,omitzero"`
	// Mouse is the mouse tracking mode the program asked for: "" (none), "x10", "normal", "button", or "any".
	Mouse       string `json:"mouse,omitzero"`
	FocusEvents bool   `json:"focus_events,omitzero"`
	// CursorKeys reports application cursor keys (DECCKM).
	CursorKeys bool `json:"cursor_keys,omitzero"`
	// KittyKeyboard holds the kitty keyboard protocol flags the program enabled.
	KittyKeyboard int `json:"kitty_keyboard,omitzero"`
}

// ActivityInfo is the activity section: the counters and timestamps that move with every change. Seqs count per
// session and survive manager restarts.
type ActivityInfo struct {
	// Seq grows with every change of the screen, size, or state.
	Seq uint64 `json:"seq"`
	// StartSeq is the seq at the program's (last) start.
	StartSeq uint64 `json:"start_seq"`
	// InputSeq numbers the latest input batch; 0 before any input.
	InputSeq uint64 `json:"input_seq"`
	// ResizeSeq is the seq of the latest size change.
	ResizeSeq uint64 `json:"resize_seq"`
	// Offset is the count of raw output bytes since the session started; attach streams resume from it.
	Offset     uint64    `json:"offset"`
	LastOutput time.Time `json:"last_output,omitzero"`
	// LastText is the latest change of the screen's text, the clock of idle conditions.
	LastText time.Time `json:"last_text,omitzero"`
	// LastChange is the latest visible change, styles included.
	LastChange time.Time `json:"last_change,omitzero"`
	LastInput  time.Time `json:"last_input,omitzero"`
}

// AttentionInfo is the attention section.
type AttentionInfo struct {
	// Flag is the attention text set by PATCH; empty when not flagged.
	Flag          string        `json:"flag,omitzero"`
	Bells         uint64        `json:"bells"`
	Notifications uint64        `json:"notifications"`
	Notification  *Notification `json:"notification,omitzero"` // the latest one
	// Hit is the number of the latest alert hit, and HitAlerts the alerts in it.
	Hit       uint64   `json:"hit,omitzero"`
	HitAlerts []string `json:"hit_alerts,omitzero"`
	// Alerts are the names of the configured alerts.
	Alerts []string `json:"alerts,omitzero"`
	// Seen holds what clients acknowledged.
	Seen Seen `json:"seen"`
	// Assistant reports the pause of the session's assistants and assistant input waiting for people.
	Assistant AssistantInfo `json:"assistant,omitzero"`
}

// Notification is a desktop notification a program sent (OSC 9 or OSC 777).
type Notification struct {
	Title string    `json:"title,omitzero"`
	Text  string    `json:"text"`
	At    time.Time `json:"at"`
}

// Seen is what clients acknowledged with Ack.
type Seen struct {
	Seq           uint64    `json:"seq"`
	Bells         uint64    `json:"bells"`
	Notifications uint64    `json:"notifications"`
	Hit           uint64    `json:"hit"`
	At            time.Time `json:"at,omitzero"`
}

// RecordingInfo is the recording section, a summary of [Recording].
type RecordingInfo struct {
	Active   bool         `json:"active"`
	Path     string       `json:"path,omitzero"`
	Format   RecordFormat `json:"format,omitzero"`
	Started  time.Time    `json:"started,omitzero"`
	Segments int          `json:"segments,omitzero"` // completed segments
}

// ShellState is what the shell's marks say it is doing.
type ShellState string

// Shell states.
const (
	ShellUnknown ShellState = "unknown" // no marks seen
	ShellPrompt  ShellState = "prompt"  // at the primary prompt
	ShellRunning ShellState = "running" // a command runs
)

// ShellInfo is the shell section, from OSC 133 marks.
type ShellInfo struct {
	State ShellState `json:"state"`
	// PromptSeq counts primary prompts; Require.Prompt refers to it.
	PromptSeq uint64 `json:"prompt_seq"`
	// Commands is the number of the latest command record.
	Commands uint64 `json:"commands"`
	// LastExit is the exit code of the latest command record; nil when that record has none (guessed records never
	// do).
	LastExit *int `json:"last_exit,omitzero"`
	// LastLine is the last non-blank line of the screen, cleaned of control characters.
	LastLine string `json:"last_line,omitzero"`
}

// PolicyInfo is the policy section.
type PolicyInfo struct {
	ReadOnly bool `json:"read_only,omitzero"`
	// Clipboard reports the effective clipboard policy: whether OSC 52 writes reach attached clients.
	Clipboard bool          `json:"clipboard,omitzero"`
	SelfMeta  []string      `json:"self_meta,omitzero"`
	Limits    SessionLimits `json:"limits,omitzero"`
	// Assistant is the policy for input marked as an assistant's, as in the spec.
	Assistant AssistantPolicy `json:"assistant,omitzero"`
	// Expires is when a limit will next stop the session, if one is set.
	Expires time.Time `json:"expires,omitzero"`
}

// ClientsInfo is the clients section: counts by role, and the writer.
type ClientsInfo struct {
	Writer   *ClientRef `json:"writer,omitzero"`
	Viewers  int        `json:"viewers"`
	Previews int        `json:"previews"`
	Leases   int        `json:"leases"`
	Feeds    int        `json:"feeds"`
}

// ClientRef names a connected client.
type ClientRef struct {
	ID    ID     `json:"id"`
	Label string `json:"label,omitzero"`
}

// StreamKind names a stream.
type StreamKind string

// Streams.
const (
	StreamAttach StreamKind = "attach" // a session's terminal, as viewer, writer, or preview
	StreamFeed   StreamKind = "feed"   // a bridge session's bytes, from its client
	StreamLease  StreamKind = "lease"  // holds a session alive and nothing else
	StreamEvents StreamKind = "events" // session changes across the server
	StreamTopics StreamKind = "topics" // a group's topics
)

// ClientInfo describes one connected stream of a session.
type ClientInfo struct {
	ID     ID         `json:"id"`
	Stream StreamKind `json:"stream"`
	Role   AttachRole `json:"role,omitzero"`
	Label  string     `json:"label,omitzero"`
	Since  time.Time  `json:"since"`
	// EndOnClose reports a stream whose end stops the session.
	EndOnClose bool `json:"end_on_close,omitzero"`
	// Principal describes who opened it, without secrets.
	Principal string `json:"principal,omitzero"`
}

// OverInfo is the over section: the box relation in both directions.
type OverInfo struct {
	// Under is set on a box: the session it is drawn over and how.
	Under *Box `json:"under,omitzero"`
	// Boxes is set on a session with boxes over it: their IDs, oldest first.
	Boxes []ID `json:"boxes,omitzero"`
}

// Box describes a box's relation to its underlying session.
type Box struct {
	Session  ID       `json:"session"`
	Title    string   `json:"title,omitzero"`
	Backdrop Backdrop `json:"backdrop,omitzero"`
	Grab     Grab     `json:"grab"`
	// Shown reports that a client has shown the box; Held that a client has typed into it.
	Shown bool `json:"shown,omitzero"`
	Held  bool `json:"held,omitzero"`
}
