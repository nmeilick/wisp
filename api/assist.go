package api

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Support for assistants: programs that watch a session and propose input, or type with a person nearby. wisp
// contains no AI; it gives assistants a few hooks and enforces the limits, so safety does not depend on the
// assistant behaving.
//
// An assistant principal is one that may read a session but not type into it: a watch or suggest token. A person
// with operate pauses a session's assistants with SessionPatch.Paused; while paused they see nothing of the session,
// and afterwards they never see the records of the commands that ran meanwhile, only how many there were
// (AssistantInfo.Unseen). What stays on the screen or in its history stays readable.
//
// An assistant that may type marks its input with Batch.Assistant; such input yields to people as the session's
// Policy.Assistant says. Input with a token marked as an assistant's (TokenSpec.Assistant) always counts as an
// assistant's, so for such tokens wisp enforces the mark too; people may set it to yield of their own accord.
//
// An assistant with a suggest token proposes input with SessionPatch.Suggestion; the session keeps the proposal, so it
// survives a manager restart, and reports it in AssistantInfo.Suggestion.

// Yield modes of an AssistantPolicy.
const (
	YieldWriter = "writer" // wait while a writer is attached and for the quiet time after a person typed (the default)
	YieldTyping = "typing" // wait only for the quiet time after a person typed
	YieldOff    = "off"    // never wait for people; paused assistants and hidden input still stop assistant input
)

// DefaultAssistantQuiet is how long after a person's last input assistant input waits when the policy gives no
// quiet time.
const DefaultAssistantQuiet = 2 * time.Second

// MaxAssistantWait bounds AssistantPolicy.Wait.
const MaxAssistantWait = 10 * time.Minute

// AssistantPolicy says when input marked as an assistant's (Batch.Assistant) waits for people. It always waits while
// the session's assistants are paused and while the terminal reads hidden input (a password prompt); Yield adds the
// writer and recent typing.
type AssistantPolicy struct {
	// Yield is YieldWriter (the default), YieldTyping, or YieldOff.
	Yield string `json:"yield,omitzero"`
	// Quiet is how long after a person's last input assistant input still waits; zero means DefaultAssistantQuiet.
	Quiet Duration `json:"quiet_ms,omitzero"`
	// Wait is how long assistant input waits for people before it fails with guard "assistant"; zero fails at once.
	// At most MaxAssistantWait.
	Wait Duration `json:"wait_ms,omitzero"`
}

// QuietTime returns the quiet time with its default applied.
func (p AssistantPolicy) QuietTime() time.Duration {
	if p.Quiet <= 0 {
		return DefaultAssistantQuiet
	}
	return p.Quiet.Std()
}

func (p AssistantPolicy) validate(field string) error {
	switch p.Yield {
	case "", YieldWriter, YieldTyping, YieldOff:
	default:
		return Invalid(field+".yield", "must be writer, typing, or off")
	}
	if p.Quiet < 0 || p.Quiet.Std() > MaxAssistantWait {
		return Invalid(field+".quiet_ms", "must be 0 to %d ms", MaxAssistantWait.Milliseconds())
	}
	if p.Wait < 0 || p.Wait.Std() > MaxAssistantWait {
		return Invalid(field+".wait_ms", "must be 0 to %d ms", MaxAssistantWait.Milliseconds())
	}
	return nil
}

// Reasons assistant input waits, in AssistantInfo.Yield and in the message of a guard "assistant" failure.
const (
	AssistWaitPaused = "paused"       // a person paused the session's assistants
	AssistWaitHidden = "hidden_input" // the terminal reads hidden input
	AssistWaitWriter = "writer"       // a writer is attached
	AssistWaitTyped  = "typed"        // a person typed within the quiet time
	AssistWaitBox    = "box"          // a box is shown over the session or starting over it
)

// AssistantInfo is the assistant part of the attention section.
type AssistantInfo struct {
	// Paused reports that a person paused the session's assistants (SessionPatch.Paused), since PausedAt.
	Paused   bool      `json:"paused,omitzero"`
	PausedAt time.Time `json:"paused_at,omitzero"`
	// Unseen counts the commands that ended while the assistants were paused; assistants never see their records.
	Unseen uint64 `json:"unseen,omitzero"`
	// Waiting counts assistant batches that wait for people now, and Yield is why the newest of them waits.
	Waiting int    `json:"waiting,omitzero"`
	Yield   string `json:"yield,omitzero"`
	// Refused counts assistant batches that failed because people did not finish within the policy's wait.
	Refused uint64 `json:"refused,omitzero"`
	// Suggestion is the open input proposal of an assistant, if any.
	Suggestion *Suggestion `json:"suggestion,omitzero"`
}

// MaxSuggestionBytes bounds a suggestion's text.
const MaxSuggestionBytes = 16 << 10

// Suggestion is input an assistant proposes for a session (SessionPatch.Suggestion). A session holds at most one; a
// new one replaces it. It reaches the program only when a person with operate accepts it and types it with their own
// rights.
type Suggestion struct {
	// Text is the proposed input, pasted at the cursor on accept; the person decides whether to run it. It holds no
	// control characters but tabs, so pasting it can never press Enter or send an escape sequence.
	Text string `json:"text"`
	// Note explains the proposal to the person; it holds no control characters but newlines and tabs.
	Note string `json:"note,omitzero"`
	// By names the assistant, as it says itself.
	By string `json:"by,omitzero"`
	// At is when the session took the suggestion; the session sets it.
	At time.Time `json:"at,omitzero"`
}

// Validate checks the suggestion.
func (s Suggestion) Validate() error {
	if s.Text == "" || len(s.Text) > MaxSuggestionBytes || !utf8.ValidString(s.Text) || controlIn(s.Text, "\t") {
		return Invalid("text", "must be 1 to %d bytes of UTF-8 without control characters but tabs", MaxSuggestionBytes)
	}
	if len(s.Note) > MaxSuggestionBytes || !utf8.ValidString(s.Note) || controlIn(s.Note, "\t\n") {
		return Invalid("note", "must be UTF-8 of at most %d bytes without control characters but tabs and newlines",
			MaxSuggestionBytes)
	}
	if len(s.By) > MaxLabelBytes || hasControl(s.By) {
		return Invalid("by", "must be at most %d bytes without control characters", MaxLabelBytes)
	}
	return nil
}

// controlIn reports whether s holds a control character (C0, DEL, or C1) that allow does not list.
func controlIn(s, allow string) bool {
	for _, r := range s {
		if unicode.IsControl(r) && !strings.ContainsRune(allow, r) {
			return true
		}
	}
	return false
}
