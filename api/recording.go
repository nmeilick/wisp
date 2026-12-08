package api

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// RecordFormat is a recording file format.
type RecordFormat string

// Recording formats.
const (
	RecordCast  RecordFormat = "cast"  // asciicast v2 (the default)
	RecordTrace RecordFormat = "trace" // wisp's trace: output, input, resizes, marks, and modes with exact timing
)

// RecordingSpec starts a file recording (PUT on the recording, or Spec.Record at creation). A live recording is not a
// file: it is an attach stream with timestamps (AttachOptions.Timestamps).
type RecordingSpec struct {
	Format RecordFormat `json:"format,omitzero"`
	// Path is the absolute file path; empty puts the file into the server's recording directory, which needs
	// persistence. A path outside the recording directory needs a server that allows such paths, and the record.file
	// action.
	Path string `json:"path,omitzero"`
	// Input records what was typed (always in trace recordings).
	Input bool `json:"input,omitzero"`
	// Passwords records every line as typed, without secret marks: the old name of a recording without the
	// Secrets check. It goes with no Secrets mode.
	Passwords bool `json:"passwords,omitzero"`
	// Secrets says what happens to a typed line that looks like a secret (typed while the terminal hid input, or
	// typed without echo at a password-like prompt): marked (the default), sealed for an auditor's key, or dropped.
	Secrets SecretMode `json:"secrets,omitzero"`
	// SealKey is the auditor's public key (SealKeyPrefix and base64) the seal mode encrypts secret lines to; empty
	// uses the server's. A key without a mode means seal.
	SealKey string `json:"seal_key,omitzero"`
	// SecretPrompt is the regular expression (RE2) a prompt must match for an unechoed line to count as a secret;
	// empty uses DefaultSecretPrompt.
	SecretPrompt string `json:"secret_prompt,omitzero"`
	// Until stops the recording when any of these conditions holds; Fail is not allowed.
	Until []Condition `json:"until,omitzero"`
	// Max stops the recording after this long.
	Max Duration `json:"max_ms,omitzero"`
	// RotateBytes seals the file and starts the next segment whenever it grows past this size (cast only).
	RotateBytes int64 `json:"rotate_bytes,omitzero"`
}

// Validate checks the spec.
func (r RecordingSpec) Validate(l Limits) error {
	switch r.Format {
	case "", RecordCast, RecordTrace:
	default:
		return Invalid("format", "unknown format %q", r.Format)
	}
	if r.Path != "" && (!filepath.IsAbs(r.Path) || strings.IndexByte(r.Path, 0) >= 0) {
		return Invalid("path", "must be an absolute path on the server")
	}
	if len(r.Until) > 0 {
		if err := validateAny(r.Until, "until", l, false); err != nil {
			return err
		}
	}
	if r.Max > l.MaxRecording {
		return Invalid("max_ms", "must be at most %d ms", l.MaxRecording.Millis())
	}
	if r.RotateBytes < 0 {
		return Invalid("rotate_bytes", "must not be negative")
	}
	if r.RotateBytes > 0 && r.Format == RecordTrace {
		return Invalid("rotate_bytes", "trace recordings do not rotate")
	}
	switch r.Secrets {
	case "", SecretsMark, SecretsSeal, SecretsDrop:
	default:
		return Invalid("secrets", "unknown mode %q (mark, seal, drop)", r.Secrets)
	}
	if r.Passwords && (r.Secrets != "" || r.SealKey != "") {
		return Invalid("passwords", "records every line as typed: not with secrets or seal_key")
	}
	if r.SealKey != "" {
		if _, err := ParseSealKey(r.SealKey); err != nil {
			return Invalid("seal_key", "%v", err)
		}
		if r.Secrets != "" && r.Secrets != SecretsSeal {
			return Invalid("seal_key", "goes with secrets %q", SecretsSeal)
		}
	}
	if len(r.SecretPrompt) > maxSecretPrompt {
		return Invalid("secret_prompt", "must be at most %d bytes", maxSecretPrompt)
	}
	if r.SecretPrompt != "" {
		if _, err := regexp.Compile(r.SecretPrompt); err != nil {
			return Invalid("secret_prompt", "%v", err)
		}
	}
	return nil
}

// RecordPolicy is what a server's own configuration requires of every recording of typed input, file recordings
// and live recording streams alike; clients cannot get around it. It sets a floor (Secrets, SealKey, Input) and a
// ceiling (AllowSecrets). The zero value sets none.
type RecordPolicy struct {
	// Secrets is the weakest secrets mode allowed: drop is below mark, mark below seal. Empty allows any.
	Secrets SecretMode `json:"secrets,omitzero"`
	// SealKey is the auditor's key every recording seals suspected secrets to; it implies Secrets seal.
	SealKey string `json:"seal_key,omitzero"`
	// Input requires casts to record typed input.
	Input bool `json:"input,omitzero"`
	// AllowSecrets lists the only secrets modes recordings may use; empty allows every mode. A spec that leaves
	// the mode out gets the floor, else mark, and when that mode is not listed the weakest listed mode at or above
	// the floor. For example, {drop} keeps suspected secrets out of every recording, neither marked nor sealed.
	AllowSecrets []SecretMode `json:"allow_secrets,omitzero"`
}

// Active reports whether the policy sets anything.
func (p RecordPolicy) Active() bool {
	return p.Secrets != "" || p.SealKey != "" || p.Input || len(p.AllowSecrets) > 0
}

// floor returns the weakest secrets mode the policy allows by its floor, or empty.
func (p RecordPolicy) floor() SecretMode {
	if p.SealKey != "" {
		return SecretsSeal
	}
	return p.Secrets
}

// Raise returns p held to another server's policy q, for a session that server adopted: Input when either requires
// it, the stronger floor, q's seal key when it names one (an auditor's new key replaces the old), and only the
// secrets modes both ceilings allow. Where the two cannot both hold (no allowed mode left at or above the floor, or
// only seal left without a key to seal to while q alone has a mode that needs none), q's own rules win, so the
// adopting server's policy is always met. It never weakens q.
func (p RecordPolicy) Raise(q RecordPolicy) RecordPolicy {
	r := p
	r.Input = p.Input || q.Input
	if secretRank(q.floor()) > secretRank(r.floor()) {
		r.Secrets = q.Secrets
	}
	if q.SealKey != "" {
		r.SealKey = q.SealKey
	}
	r.AllowSecrets = narrowModes(p.AllowSecrets, q.AllowSecrets)
	if r.Validate() != nil || needsSealKey(r) && !needsSealKey(q) {
		r = q
		r.AllowSecrets = slices.Clone(q.AllowSecrets)
		r.Input = p.Input || q.Input
	}
	return r
}

// needsSealKey reports whether every recording under p must bring its own seal key: the only mode p leaves is seal,
// and p has no key of its own.
func needsSealKey(p RecordPolicy) bool {
	_, err := p.Apply(RecordingSpec{})
	return err != nil
}

// narrowModes returns the modes both lists allow, an empty list allowing every mode; with none in common, b.
func narrowModes(a, b []SecretMode) []SecretMode {
	switch {
	case len(a) == 0:
		return slices.Clone(b)
	case len(b) == 0:
		return slices.Clone(a)
	}
	var both []SecretMode
	for _, m := range b {
		if slices.Contains(a, m) {
			both = append(both, m)
		}
	}
	if len(both) == 0 {
		return slices.Clone(b)
	}
	return both
}

// Equal reports whether two policies set the same rules, the allowed modes in the same order.
func (p RecordPolicy) Equal(q RecordPolicy) bool {
	return p.Secrets == q.Secrets && p.SealKey == q.SealKey && p.Input == q.Input &&
		slices.Equal(p.AllowSecrets, q.AllowSecrets)
}

// Validate checks a server's policy.
func (p RecordPolicy) Validate() error {
	switch p.Secrets {
	case "", SecretsMark, SecretsSeal, SecretsDrop:
	default:
		return Invalid("secrets", "unknown mode %q (mark, seal, drop)", p.Secrets)
	}
	if p.SealKey != "" {
		if _, err := ParseSealKey(p.SealKey); err != nil {
			return Invalid("seal_key", "%v", err)
		}
	} else if p.Secrets == SecretsSeal {
		return Invalid("secrets", "seal needs the server's seal_key")
	}
	if len(p.AllowSecrets) == 0 {
		return nil
	}
	reachable := false
	for i, m := range p.AllowSecrets {
		if secretRank(m) == 0 {
			return Invalid(fmt.Sprintf("allow_secrets[%d]", i), "unknown mode %q (mark, seal, drop)", m)
		}
		if slices.Contains(p.AllowSecrets[:i], m) {
			return Invalid(fmt.Sprintf("allow_secrets[%d]", i), "mode %q is listed twice", m)
		}
		if secretRank(m) >= secretRank(p.floor()) {
			reachable = true
		}
	}
	if !reachable {
		return Invalid("allow_secrets", "allows no mode at or above the floor (%s)", p.floor())
	}
	if p.SealKey != "" && !slices.Contains(p.AllowSecrets, SecretsSeal) {
		return Invalid("allow_secrets", "a seal_key needs seal among the allowed modes")
	}
	return nil
}

// allows reports whether the ceiling lets recordings use mode.
func (p RecordPolicy) allows(mode SecretMode) bool {
	return len(p.AllowSecrets) == 0 || slices.Contains(p.AllowSecrets, mode)
}

// weakestAllowed returns the weakest listed mode at or above the floor.
func (p RecordPolicy) weakestAllowed() SecretMode {
	var best SecretMode
	for _, m := range p.AllowSecrets {
		if secretRank(m) >= secretRank(p.floor()) && (best == "" || secretRank(m) < secretRank(best)) {
			best = m
		}
	}
	return best
}

// secretRank orders secrets modes from weakest (passwords: no marks at all) to strongest.
func secretRank(m SecretMode) int {
	switch m {
	case SecretsDrop:
		return 1
	case SecretsMark:
		return 2
	case SecretsSeal:
		return 3
	}
	return 0
}

// Apply returns spec under the policy: modes and keys the spec leaves out become the policy's, Input is set when
// the policy requires it, and a spec that asks for less (passwords, a weaker mode, another seal key, its own secret
// prompt) or for a mode outside AllowSecrets fails with forbidden.
func (p RecordPolicy) Apply(spec RecordingSpec) (RecordingSpec, error) {
	if !p.Active() {
		return spec, nil
	}
	if p.Input {
		spec.Input = true
	}
	floor := p.floor()
	if floor == "" && len(p.AllowSecrets) == 0 {
		return spec, nil
	}
	if spec.Passwords {
		return spec, Errorf(CodeForbidden, "the server's recording policy decides what happens to secrets: passwords is not allowed")
	}
	if spec.SecretPrompt != "" {
		return spec, Errorf(CodeForbidden, "the server's recording policy keeps the default secret_prompt")
	}
	mode := spec.Secrets
	if mode == "" && spec.SealKey != "" {
		mode = SecretsSeal
	}
	asked := mode != ""
	if mode == "" {
		mode = floor
	}
	if mode == "" {
		mode = SecretsMark
	}
	if floor != "" && secretRank(mode) < secretRank(floor) {
		return spec, Errorf(CodeForbidden, "secrets %q is weaker than the server's recording policy (%s)", mode, floor)
	}
	if !p.allows(mode) {
		if asked {
			return spec, Errorf(CodeForbidden, "the server's recording policy does not allow secrets %q", mode)
		}
		mode = p.weakestAllowed()
	}
	if mode == SecretsSeal && p.SealKey == "" && spec.SealKey == "" {
		return spec, Invalid("seal_key", "the server's recording policy only allows seal here, which needs a seal_key")
	}
	if mode == SecretsSeal && p.SealKey != "" {
		if spec.SealKey != "" && spec.SealKey != p.SealKey {
			return spec, Errorf(CodeForbidden, "the server's recording policy seals to its own key: give no seal_key")
		}
		spec.SealKey = p.SealKey
	}
	spec.Secrets = mode
	return spec, nil
}

// SecretMode says what a recording does with a typed line that looks like a secret.
type SecretMode string

// Secret modes. Every mode records all other input as typed.
const (
	// SecretsMark records the line as typed, marked as a suspected secret with the prompt it answered; players
	// mask marked lines unless asked to reveal them.
	SecretsMark SecretMode = "mark"
	// SecretsSeal records the line encrypted to an auditor's public key, never its plain text.
	SecretsSeal SecretMode = "seal"
	// SecretsDrop records a placeholder with the prompt instead of the line. A program can fake a password prompt,
	// so this mode lets input escape the recording.
	SecretsDrop SecretMode = "drop"
)

// DefaultSecretPrompt matches a prompt line that asks for a secret: it names one and ends with a colon.
const DefaultSecretPrompt = `(?i)(password|passphrase|passcode|\bpin\b|\botp\b|token|secret|verification code)[^\n]*:\s*$`

// maxSecretPrompt bounds RecordingSpec.SecretPrompt.
const maxSecretPrompt = 1024

// SealKeyPrefix and SealPrivatePrefix start the text form of a seal key pair: an X25519 public key and its private
// key, each 32 bytes in unpadded base64url after the prefix.
const (
	SealKeyPrefix     = "wisp-seal-pub:"
	SealPrivatePrefix = "wisp-seal-key:"
)

// ParseSealKey decodes a public seal key's text form into its 32 bytes.
func ParseSealKey(s string) ([]byte, error) {
	return parseKey(s, SealKeyPrefix)
}

// ParseSealPrivateKey decodes a private seal key's text form into its 32 bytes.
func ParseSealPrivateKey(s string) ([]byte, error) {
	return parseKey(s, SealPrivatePrefix)
}

func parseKey(s, prefix string) ([]byte, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), prefix)
	if !ok {
		return nil, fmt.Errorf("a seal key starts with %q", prefix)
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil || len(b) != 32 {
		return nil, fmt.Errorf("a seal key holds 32 bytes in unpadded base64url after %q", prefix)
	}
	return b, nil
}

// RecordReason says why a recording or segment ended.
type RecordReason string

// Recording end reasons.
const (
	RecordRequest RecordReason = "request" // stopped by request
	RecordMet     RecordReason = "met"     // an Until condition held
	RecordMax     RecordReason = "max"     // Max passed
	RecordEnded   RecordReason = "ended"   // the session ended
	RecordRotate  RecordReason = "rotate"  // sealed by a rotation
	RecordFailed  RecordReason = "failed"  // writing failed
	RecordLimit   RecordReason = "limit"   // the server's size cap for one recording was reached
)

// Recording is a session's recording state.
type Recording struct {
	// Active reports whether a recording runs; the fields below Active describe it.
	Active    bool         `json:"active"`
	Path      string       `json:"path,omitzero"`
	Format    RecordFormat `json:"format,omitzero"`
	Input     bool         `json:"input,omitzero"`
	Secrets   SecretMode   `json:"secrets,omitzero"` // the settled secrets mode; empty with passwords
	Policy    bool         `json:"policy,omitzero"`  // the server's recording policy governs the session's recordings
	Bytes     int64        `json:"bytes,omitzero"`
	Started   time.Time    `json:"started,omitzero"`
	Segments  []Segment    `json:"segments,omitzero"`   // completed segments, oldest first
	Reason    RecordReason `json:"reason,omitzero"`     // in the answer to a stop: why it ended
	Previous  *Segment     `json:"previous,omitzero"`   // in the answer to a rotate: the sealed segment
	SealError string       `json:"seal_error,omitzero"` // in the answer to a rotate: sealing failed, the new segment runs
}

// Segment is one completed recording file.
type Segment struct {
	Path    string       `json:"path"`
	Bytes   int64        `json:"bytes"`
	Started time.Time    `json:"started"`
	Ended   time.Time    `json:"ended"`
	Reason  RecordReason `json:"reason"`
}

// MarkRequest places a labelled mark into the recording at the current point of the output.
type MarkRequest struct {
	Label string `json:"label"`
}

// Validate checks the mark.
func (m MarkRequest) Validate() error {
	if m.Label == "" || len(m.Label) > MaxLabelBytes || hasControl(m.Label) {
		return Invalid("label", "must be 1 to %d bytes without control characters", MaxLabelBytes)
	}
	return nil
}

// Command is the record of one shell command, from the shell's OSC 133 marks, or guessed from what the writer typed
// at a prompt-looking line when the marks are missing.
type Command struct {
	// N numbers commands from 1 in each session.
	N uint64 `json:"n"`
	// Line is the command line as the shell showed it, cut to 4 KiB.
	Line string `json:"line"`
	// Exit is the exit code the shell reported; nil when it reported none.
	Exit *int `json:"exit,omitzero"`
	// StartSeq and EndSeq are the session seqs at the command's start and end.
	StartSeq uint64    `json:"start_seq"`
	EndSeq   uint64    `json:"end_seq"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended"`
	Duration Duration  `json:"duration_ms"`
	// Dir is the working directory the shell reported (OSC 7) when the command started.
	Dir string `json:"dir,omitzero"`
	// Head and Tail are the start and the end of the output. Output that fits is all in Head; Cut reports that the
	// middle was left out.
	Head string `json:"head"`
	Tail string `json:"tail,omitzero"`
	Cut  bool   `json:"cut,omitzero"`
	// Guessed reports a record inferred without shell marks.
	Guessed bool `json:"guessed,omitzero"`
	// Paused reports a command that ended while the session's assistants were paused; assistants never see it.
	Paused bool `json:"paused,omitzero"`
	// By names who sent the latest input before the command started: the writer's label, or a batch's Label (which
	// the server sets to the caller's principal when the batch names nobody). Labels are what clients call
	// themselves; empty when no input came before the command.
	By string `json:"by,omitzero"`
	// Assistant reports that the latest input before the command started was an assistant's (Batch.Assistant, which
	// input with a token marked as an assistant's always sets).
	Assistant bool `json:"assistant,omitzero"`
}
