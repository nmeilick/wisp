package api

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// InputRef names an input: the one with a given input_seq, or the latest input at each check. It travels as an
// integer or the string "latest"; the zero value names nothing.
type InputRef struct {
	Seq    uint64
	Latest bool
}

// LatestInput is the InputRef that follows the latest input.
func LatestInput() InputRef { return InputRef{Latest: true} }

// IsZero reports whether the reference names nothing.
func (r InputRef) IsZero() bool { return r.Seq == 0 && !r.Latest }

// MarshalJSONTo writes the seq or "latest".
func (r InputRef) MarshalJSONTo(enc *jsontext.Encoder) error {
	if r.Latest {
		return enc.WriteToken(jsontext.String("latest"))
	}
	return enc.WriteToken(jsontext.Uint(r.Seq))
}

// UnmarshalJSONFrom reads a positive input_seq or "latest".
func (r *InputRef) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case '"':
		if tok.String() == "latest" {
			*r = InputRef{Latest: true}
			return nil
		}
	case '0':
		if n, err := strconv.ParseUint(tok.String(), 10, 64); err == nil && n > 0 {
			*r = InputRef{Seq: n}
			return nil
		}
	}
	return errors.New(`expected a positive input_seq or "latest"`)
}

// Until is the body of a wait: it ends when any condition in Any holds, or with outcome timeout after Timeout.
type Until struct {
	// Any holds the conditions; the first one that holds, in the order given, ends the wait.
	Any []Condition `json:"any"`
	// Timeout bounds the wait; zero means Limits.MaxWait. Running out is a result (outcome timeout), not an error.
	Timeout Duration `json:"timeout_ms,omitzero"`
	// View, when set, adds the screen at the moment the wait ended to the result.
	View *ViewSpec `json:"view,omitzero"`
}

// Validate checks the wait against the limits.
func (u Until) Validate(l Limits) error {
	if err := validateAny(u.Any, "any", l, true); err != nil {
		return err
	}
	if u.Timeout > l.MaxWait {
		return Invalid("timeout_ms", "timeout is longer than the %d ms limit", l.MaxWait.Millis())
	}
	if u.View != nil {
		if err := u.View.Validate(l); err != nil {
			return prefixed(err, "view")
		}
	}
	return nil
}

func validateAny(any []Condition, field string, l Limits, allowFail bool) error {
	if len(any) == 0 {
		return Invalid(field, "needs at least one condition")
	}
	if len(any) > l.MaxConditions {
		return Invalid(field, "takes at most %d conditions", l.MaxConditions)
	}
	for i, c := range any {
		f := fmt.Sprintf("%s[%d]", field, i)
		if c.Fail && !allowFail {
			return Invalid(f+".fail", "fail is not allowed here")
		}
		if err := c.validate(f, l, false); err != nil {
			return err
		}
	}
	return nil
}

// Condition is one thing a wait can wait for. A condition is either a conjunction (All, optionally with Fail) or a
// leaf that names exactly one kind (see [Condition.Kind]) plus the modifiers that kind allows.
//
// Text is matched on logical lines: rows joined across soft wraps, the spacer cells of wide characters skipped, and
// empty cells inside a line read as spaces. A pattern never spans lines.
type Condition struct {
	// All holds when every clause holds. Clauses are leaves: All does not nest, and clauses carry no Fail.
	All []Condition `json:"all,omitzero"`
	// Fail makes the wait end with outcome failed instead of met when this condition holds.
	Fail bool `json:"fail,omitzero"`

	// Text holds when a logical line contains this literal text.
	Text string `json:"text,omitzero"`
	// Regex holds when a logical line matches this RE2 pattern; ^ and $ hold at the line's ends.
	Regex string `json:"regex,omitzero"`
	// ICase compares Text or Regex ignoring case.
	ICase bool `json:"icase,omitzero"`
	// Gone, with Text or Regex, holds when the text was on the screen at the wait's start or appeared after it, and
	// is no longer on the screen.
	Gone bool `json:"gone,omitzero"`
	// Typed, with Text or Regex and AfterInput, is what that input typed: its echo on the cursor's line does not count
	// as a match.
	Typed string `json:"typed,omitzero"`

	// Changed holds when the text of some line changed: after Since or AfterInput when given, else after the wait
	// started.
	Changed bool `json:"changed,omitzero"`
	// Idle holds when the screen's text has not changed for this long; with Since or AfterInput, the quiet counts
	// from that point at the earliest.
	Idle Duration `json:"idle_ms,omitzero"`
	// Settled holds when, after a change of text or style since Since, AfterInput, or the wait's start, the text has
	// been quiet this long and no output waits to be processed.
	Settled Duration `json:"settled_ms,omitzero"`
	// PastInputLine, with Settled and AfterInput, requires the change to be on a line other than the one the cursor
	// was on at the input, so the input's own echo is no change.
	PastInputLine bool `json:"past_input_line,omitzero"`

	// Ended holds when the program has ended.
	Ended bool `json:"ended,omitzero"`
	// HiddenInput holds when the terminal reads a line without echo (a password prompt).
	HiddenInput bool `json:"hidden_input,omitzero"`
	// Prompt holds when the shell shows its primary prompt (OSC 133).
	Prompt bool `json:"prompt,omitzero"`
	// CommandEnded holds when a shell command ended (OSC 133); the result carries its record.
	CommandEnded bool `json:"command_ended,omitzero"`
	// AltScreen holds when the alternate screen is (true) or is not (false) showing.
	AltScreen *bool `json:"alt_screen,omitzero"`
	// Foreground holds when the terminal's foreground process group runs a program with this name.
	Foreground string `json:"foreground,omitzero"`
	// Alert holds when the named alert has a hit; "*" means any alert.
	Alert string `json:"alert,omitzero"`
	// AfterHit, with Alert, counts only hits numbered above it.
	AfterHit uint64 `json:"after_hit,omitzero"`

	// Since counts only what happened after this session seq: text on lines that changed after it, an end, prompt,
	// command, or hit after it.
	Since uint64 `json:"since,omitzero"`
	// AfterInput counts only what is new since the input: text the screen did not show at the input, and changes,
	// prompts, commands, ends, and hits after it.
	AfterInput InputRef `json:"after_input,omitzero"`
}

// Condition kinds, as [Condition.Kind] returns them.
const (
	CondAll          = "all"
	CondText         = "text"
	CondGone         = "gone"
	CondChanged      = "changed"
	CondIdle         = "idle"
	CondSettled      = "settled"
	CondEnded        = "ended"
	CondHiddenInput  = "hidden_input"
	CondPrompt       = "prompt"
	CondCommandEnded = "command_ended"
	CondAltScreen    = "alt_screen"
	CondForeground   = "foreground"
	CondAlert        = "alert"
)

// Kind returns what the condition waits for: CondAll for a conjunction, else the one leaf kind it names (CondText
// covers both Text and Regex). It returns "" when the condition names no kind or several, which Validate rejects.
func (c Condition) Kind() string {
	if len(c.All) > 0 {
		return CondAll
	}
	kinds := c.leafKinds()
	if len(kinds) != 1 {
		return ""
	}
	if kinds[0] == CondText && c.Gone {
		return CondGone
	}
	return kinds[0]
}

func (c Condition) leafKinds() []string {
	var kinds []string
	add := func(on bool, k string) {
		if on {
			kinds = append(kinds, k)
		}
	}
	add(c.Text != "" || c.Regex != "", CondText)
	add(c.Changed, CondChanged)
	add(c.Idle != 0, CondIdle)
	add(c.Settled != 0, CondSettled)
	add(c.Ended, CondEnded)
	add(c.HiddenInput, CondHiddenInput)
	add(c.Prompt, CondPrompt)
	add(c.CommandEnded, CondCommandEnded)
	add(c.AltScreen != nil, CondAltScreen)
	add(c.Foreground != "", CondForeground)
	add(c.Alert != "", CondAlert)
	return kinds
}

// Pattern compiles the condition's Text or Regex into one RE2 expression, honoring ICase. It returns nil for other
// kinds.
func (c Condition) Pattern() (*regexp.Regexp, error) {
	var expr string
	switch {
	case c.Regex != "":
		expr = c.Regex
	case c.Text != "":
		expr = regexp.QuoteMeta(c.Text)
	default:
		return nil, nil
	}
	if c.ICase {
		expr = "(?i)" + expr
	}
	return regexp.Compile(expr)
}

// Validate checks one condition on its own; Until.Validate checks a whole wait.
func (c Condition) Validate(l Limits) error { return c.validate("", l, false) }

func (c Condition) validate(field string, l Limits, insideAll bool) error {
	at := func(name string) string { return joinField(field, name) }
	if len(c.All) > 0 {
		if insideAll {
			return Invalid(at("all"), "all does not nest")
		}
		if len(c.All) > MaxAllClauses {
			return Invalid(at("all"), "takes at most %d clauses", MaxAllClauses)
		}
		if c.hasLeafFields() {
			return Invalid(field, "all takes no other members except fail")
		}
		for i, sub := range c.All {
			f := fmt.Sprintf("%s[%d]", at("all"), i)
			if sub.Fail {
				return Invalid(f+".fail", "fail is not allowed inside all")
			}
			if err := sub.validate(f, l, true); err != nil {
				return err
			}
		}
		return nil
	}
	kind := c.Kind()
	if kind == "" {
		if kinds := c.leafKinds(); len(kinds) > 1 {
			return Invalid(field, "names %s at once; a condition names one kind, combine several with all", strings.Join(kinds, " and "))
		}
		return Invalid(field, "waits for nothing: give it text, regex, changed, idle_ms, settled_ms, ended, hidden_input, prompt, command_ended, alt_screen, foreground, alert, or all")
	}
	if c.Text != "" && c.Regex != "" {
		return Invalid(at("regex"), "give text or regex, not both")
	}
	if c.Since != 0 && !c.AfterInput.IsZero() {
		return Invalid(at("after_input"), "give since or after_input, not both")
	}
	if c.ICase && kind != CondText && kind != CondGone {
		return Invalid(at("icase"), "icase goes with text or regex")
	}
	if c.Typed != "" && (kind != CondText || c.AfterInput.IsZero()) {
		return Invalid(at("typed"), "typed needs text or regex and after_input")
	}
	if c.PastInputLine && (kind != CondSettled || c.AfterInput.IsZero()) {
		return Invalid(at("past_input_line"), "past_input_line needs settled_ms and after_input")
	}
	if c.AfterHit != 0 && kind != CondAlert {
		return Invalid(at("after_hit"), "after_hit goes with alert")
	}
	if c.Gone && kind != CondGone {
		return Invalid(at("gone"), "gone goes with text or regex")
	}
	switch kind {
	case CondGone, CondAltScreen, CondForeground:
		if c.Since != 0 || !c.AfterInput.IsZero() {
			return Invalid(field, "%s is a present state: it takes no since or after_input", kind)
		}
	}
	switch kind {
	case CondText, CondGone:
		if err := checkPattern(c, field, l); err != nil {
			return err
		}
		if c.Typed != "" {
			if len(c.Typed) > l.MaxMatchBytes || strings.ContainsAny(c.Typed, "\r\n") {
				return Invalid(at("typed"), "typed must be at most %d bytes without line breaks", l.MaxMatchBytes)
			}
		}
	case CondForeground:
		if len(c.Foreground) > MaxForeground || hasControl(c.Foreground) {
			return Invalid(at("foreground"), "foreground must be at most %d bytes without control characters", MaxForeground)
		}
	case CondAlert:
		if c.Alert != "*" {
			if err := CheckName(c.Alert); err != nil {
				return Invalid(at("alert"), "alert must be an alert's name or \"*\": name %v", err)
			}
		}
	}
	return nil
}

func checkPattern(c Condition, field string, l Limits) error {
	name, text := "text", c.Text
	if c.Regex != "" {
		name, text = "regex", c.Regex
	}
	f := joinField(field, name)
	if len(text) > l.MaxMatchBytes {
		return Invalid(f, "is longer than %d bytes", l.MaxMatchBytes)
	}
	if strings.ContainsAny(text, "\r\n") {
		return Invalid(f, "must not contain a line break: text is matched one line at a time")
	}
	if _, err := c.Pattern(); err != nil {
		return Invalid(f, "is no valid RE2 expression: %v", err)
	}
	return nil
}

func (c Condition) hasLeafFields() bool {
	return c.Text != "" || c.Regex != "" || c.ICase || c.Gone || c.Typed != "" || c.Changed || c.Idle != 0 ||
		c.Settled != 0 || c.PastInputLine || c.Ended || c.HiddenInput || c.Prompt || c.CommandEnded ||
		c.AltScreen != nil || c.Foreground != "" || c.Alert != "" || c.AfterHit != 0 || c.Since != 0 ||
		!c.AfterInput.IsZero()
}

func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// prefixed puts field in front of an *Error's Field.
func prefixed(err error, field string) error {
	if e, ok := err.(*Error); ok {
		e.Field = joinField(field, e.Field)
	}
	return err
}

// Outcome is how a wait ended. Every outcome is a successful answer; only a request that cannot wait is an error.
type Outcome string

// Wait outcomes.
const (
	OutcomeMet     Outcome = "met"     // a condition without Fail held (WaitResult.Met says which)
	OutcomeFailed  Outcome = "failed"  // a condition with Fail held
	OutcomeTimeout Outcome = "timeout" // the timeout passed first
	OutcomeEnded   Outcome = "ended"   // the program ended and no condition can hold any more
	OutcomeGone    Outcome = "gone"    // the session was removed during the wait
)

// WaitResult is the answer to a wait.
type WaitResult struct {
	Outcome Outcome `json:"outcome"`
	// Met is the index in Until.Any of the condition that held, for outcomes met and failed.
	Met *int `json:"met,omitzero"`
	// Seq is the session's seq when the wait ended; a follow-up wait passes it as Since to see only newer changes.
	Seq uint64 `json:"seq"`
	// InputSeq is the session's latest input_seq when the wait ended.
	InputSeq uint64 `json:"input_seq"`
	// Screen is the requested view at the moment the wait ended.
	Screen *Screen `json:"screen,omitzero"`
	// Command is the record of the command whose end met a CommandEnded condition.
	Command *Command `json:"command,omitzero"`
	// Hits are the alert hits that met Alert conditions.
	Hits []AlertHit `json:"hits,omitzero"`
	// Missed counts hits after AfterHit that the session's hit log no longer holds.
	Missed uint64 `json:"missed,omitzero"`
	// Lost counts rows that scrolled out of the history before the wait could check them.
	Lost uint64 `json:"lost,omitzero"`
}
