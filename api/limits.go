package api

import "time"

// Defaults that requests fall back to when a member is zero.
const (
	DefaultCols = 120
	DefaultRows = 40
)

// MaxCols and MaxRows are the largest terminal any wisp server accepts; Limits.MaxCols and Limits.MaxRows may only be
// lower.
const (
	MaxCols = 1000
	MaxRows = 1000
)

// Fixed limits that are part of the wire contract and do not vary between servers.
const (
	MaxNameBytes      = 64   // session, member, group, alert, and token label names
	MaxTopicBytes     = 128  // topic names
	MaxMetaKeyBytes   = 64   // meta keys
	MaxMetaValueBytes = 4096 // meta values
	MaxLabelBytes     = 256  // writer and client labels, recording marks
	MaxAllClauses     = 8    // clauses inside one Condition.All
	MaxForeground     = 256  // foreground program names in conditions
	MaxPromptPaste    = 4096 // the one paste a prompt-guarded batch may carry
)

// Limits are the configurable bounds a server enforces and reports in discovery. Validate methods take them so every
// layer checks requests against the same numbers. Servers fill every field; [DefaultLimits] gives the standard values.
type Limits struct {
	MaxCols         int      `json:"max_cols"`          // terminal width
	MaxRows         int      `json:"max_rows"`          // terminal height
	MaxScrollback   int64    `json:"max_scrollback"`    // scrollback bytes per session
	MaxRequestBytes int64    `json:"max_request_bytes"` // JSON request bodies
	MaxFrameBytes   int64    `json:"max_frame_bytes"`   // one stream frame, text or binary
	MaxScreenBytes  int64    `json:"max_screen_bytes"`  // one screen answer; larger views are cut
	MaxWait         Duration `json:"max_wait_ms"`       // the longest wait timeout, also the default
	MaxSteps        int      `json:"max_steps"`         // steps in one input batch
	MaxSleep        Duration `json:"max_sleep_ms"`      // one sleep step
	MaxSleepTotal   Duration `json:"max_sleep_total_ms"`
	MaxConditions   int      `json:"max_conditions"`  // entries in Until.Any
	MaxMatchBytes   int      `json:"max_match_bytes"` // text and regex patterns, typed text
	MaxAlerts       int      `json:"max_alerts"`      // alerts per session
	MaxArgs         int      `json:"max_args"`        // argv and env entries each
	MaxMetaKeys     int      `json:"max_meta_keys"`   // meta pairs per session
	MaxMembers      int      `json:"max_members"`     // member specs per group
	MaxLifetime     Duration `json:"max_lifetime_ms"` // the longest idle or lifetime limit
	MaxRecording    Duration `json:"max_recording_ms"`
	MaxTopicData    int64    `json:"max_topic_data"` // the data of one topic message
}

// DefaultLimits returns the standard limits.
func DefaultLimits() Limits {
	return Limits{
		MaxCols:         MaxCols,
		MaxRows:         MaxRows,
		MaxScrollback:   1 << 30,
		MaxRequestBytes: 1 << 20,
		MaxFrameBytes:   1 << 20,
		MaxScreenBytes:  16<<20 - 1,
		MaxWait:         Duration(600 * time.Second),
		MaxSteps:        1024,
		MaxSleep:        Duration(time.Second),
		MaxSleepTotal:   Duration(2 * time.Second),
		MaxConditions:   64,
		MaxMatchBytes:   4096,
		MaxAlerts:       32,
		MaxArgs:         4096,
		MaxMetaKeys:     64,
		MaxMembers:      256,
		MaxLifetime:     Duration(365 * 24 * time.Hour),
		MaxRecording:    Duration(24 * time.Hour),
		MaxTopicData:    256 << 10,
	}
}
