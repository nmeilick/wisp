package api

import (
	"fmt"
	"time"
)

// Alert is a named persistent condition. While the session runs, every time the condition comes to hold the session
// records a hit: a text condition hits once for each line that comes to show the text, the other kinds on each edge
// from not holding to holding. Hits raise the attention counters, appear as alert events, and can end waits through
// Condition.Alert.
type Alert struct {
	Name string `json:"name"`
	// When is the condition. It is a single leaf or an All of leaves, of the kinds text, idle, hidden_input,
	// prompt, command_ended, alt_screen, foreground, or ended, without since, after_input, gone, typed, or fail,
	// because those refer to one wait's starting point.
	When Condition `json:"when"`
}

// Validate checks one alert; field prefixes error paths.
func (a Alert) Validate(field string, l Limits) error {
	if err := CheckName(a.Name); err != nil {
		return Invalid(joinField(field, "name"), "alert name %v", err)
	}
	when := joinField(field, "when")
	if a.When.Fail {
		return Invalid(when+".fail", "an alert cannot fail")
	}
	if err := a.When.validate(when, l, false); err != nil {
		return err
	}
	leaves := a.When.All
	if len(leaves) == 0 {
		leaves = []Condition{a.When}
	}
	for i, c := range leaves {
		f := when
		if len(a.When.All) > 0 {
			f = fmt.Sprintf("%s.all[%d]", when, i)
		}
		switch c.Kind() {
		case CondText, CondIdle, CondHiddenInput, CondPrompt, CondCommandEnded, CondAltScreen, CondForeground, CondEnded:
		default:
			return Invalid(f, "an alert cannot watch for %s", c.Kind())
		}
		if c.Since != 0 || !c.AfterInput.IsZero() || c.Typed != "" {
			return Invalid(f, "an alert has no starting point: it takes no since, after_input, or typed")
		}
	}
	return nil
}

// ValidateAlerts checks a session's alert list: each alert, unique names, and the count limit.
func ValidateAlerts(alerts []Alert, field string, l Limits) error {
	if len(alerts) > l.MaxAlerts {
		return Invalid(field, "takes at most %d alerts", l.MaxAlerts)
	}
	seen := map[string]bool{}
	for i, a := range alerts {
		f := fmt.Sprintf("%s[%d]", field, i)
		if err := a.Validate(f, l); err != nil {
			return err
		}
		if seen[a.Name] {
			return Invalid(f+".name", "alert %q is defined twice", a.Name)
		}
		seen[a.Name] = true
	}
	return nil
}

// HitRegion says where a hit's line was when the hit was recorded.
type HitRegion string

// Hit regions.
const (
	HitVisible    HitRegion = "visible"    // on the visible screen
	HitScrollback HitRegion = "scrollback" // in the history
	HitLost       HitRegion = "lost"       // scrolled out of the history before it could be located
)

// AlertHit is one recorded hit. A session keeps its latest hits in a bounded log.
type AlertHit struct {
	// N numbers hits from 1 in each session.
	N uint64 `json:"n"`
	// Alerts are the names of the alerts that hit at once.
	Alerts []string  `json:"alerts"`
	At     time.Time `json:"at"`
	// Seq is the session seq of the change that caused the hit.
	Seq uint64 `json:"seq"`
	// Line is the logical line that matched, for text alerts, cut to 512 bytes.
	Line   string    `json:"line,omitzero"`
	Region HitRegion `json:"region,omitzero"`
	// Row is the line's row when Region is visible or scrollback: 1 for the top visible row, 0 and below for history.
	Row int64 `json:"row,omitzero"`
	// Suppressed counts hits folded into this one by the rate limit of ten hits a second per alert.
	Suppressed uint64 `json:"suppressed,omitzero"`
}
