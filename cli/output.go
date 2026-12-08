package cli

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
)

// printJSON writes v as one indented JSON object with a trailing newline. Results that are not objects are wrapped
// by their callers, so automation always reads an object.
func (a *app) printJSON(v any) error {
	return writeJSON(a.stdout, v, true)
}

// printJSONLine writes v as compact JSON on one line: the form of streams (events, do steps).
func (a *app) printJSONLine(v any) error {
	return writeJSON(a.stdout, v, false)
}

func writeJSON(w io.Writer, v any, indent bool) error {
	opts := []json.Options{json.Deterministic(true)}
	if indent {
		opts = append(opts, jsontext.WithIndent("  "))
	}
	b, err := json.Marshal(v, opts...)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = w.Write(b)
	return err
}

// table writes rows of cells aligned in columns separated by two spaces; the last column is not padded.
func table(w io.Writer, rows [][]string) {
	if len(rows) == 0 {
		return
	}
	widths := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			if i < len(widths) && i < len(r)-1 && runeLen(c) > widths[i] {
				widths[i] = runeLen(c)
			}
		}
	}
	var b strings.Builder
	for _, r := range rows {
		b.Reset()
		for i, c := range r {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(c)
			if i < len(r)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-runeLen(c)))
			}
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

func runeLen(s string) int { return len([]rune(s)) }

// sessionLabel names a session for people: its name, else its number, else its id.
func sessionLabel(info api.SessionInfo) string {
	switch {
	case info.Name != "":
		return info.Name
	case info.Number > 0:
		return fmt.Sprintf("#%d", info.Number)
	default:
		return string(info.ID)
	}
}

// sessionState is the STATE column of list: what the session does now, in a word or two.
func sessionState(info api.SessionInfo, now time.Time) string {
	p := info.Process
	if p == nil {
		if info.Locked {
			return "locked"
		}
		return "-"
	}
	switch p.State {
	case api.StatePending:
		return "pending"
	case api.StateLost:
		return "lost"
	case api.StateEnded:
		return exitWord(p.Exit)
	}
	if t := info.Terminal; t != nil && t.HiddenInput != nil && *t.HiddenInput {
		return "password?"
	}
	if at := info.Attention; at != nil {
		if at.Hit > at.Seen.Hit && len(at.HitAlerts) > 0 {
			name := at.HitAlerts[0]
			if len(name) > 12 {
				name = name[:12]
			}
			return name
		}
		if at.Bells > at.Seen.Bells {
			return "bell"
		}
		if at.Notifications > at.Seen.Notifications {
			return "notify"
		}
	}
	if act := info.Activity; act != nil && !act.LastText.IsZero() {
		if quiet := now.Sub(act.LastText); quiet >= time.Minute {
			return "quiet " + formatAge(quiet)
		}
	}
	return "running"
}

// exitWord says how a program ended: done (exit 0), stopped, failed N, failed SIGNAL, or the end cause.
func exitWord(e *api.Exit) string {
	if e == nil {
		return "ended"
	}
	switch e.EndedBy {
	case "":
	case api.EndedByStop, api.EndedByShutdown:
		return "stopped"
	case api.EndedByLost:
		return "lost"
	default:
		return string(e.EndedBy)
	}
	switch {
	case e.Code != nil && *e.Code == 0:
		return "done"
	case e.Code != nil:
		return fmt.Sprintf("failed %d", *e.Code)
	case e.Signal != "":
		return "failed " + e.Signal
	}
	return "ended"
}

// exitField is the exit=... of outcome lines: the code, the signal, or how it was stopped.
func exitField(e *api.Exit) string {
	if e == nil {
		return "-"
	}
	switch {
	case e.EndedBy == api.EndedByStop || e.EndedBy == api.EndedByShutdown:
		return "stopped"
	case e.Code != nil:
		return fmt.Sprintf("%d", *e.Code)
	case e.Signal != "":
		return e.Signal
	case e.EndedBy != "":
		return string(e.EndedBy)
	}
	return "-"
}

// needsAttention is list's ! mark: something happened since a client last showed the session to someone.
func needsAttention(info api.SessionInfo) bool {
	at := info.Attention
	if at == nil {
		return false
	}
	if at.Bells > at.Seen.Bells || at.Notifications > at.Seen.Notifications || at.Hit > at.Seen.Hit || at.Flag != "" {
		return true
	}
	if p := info.Process; p != nil && p.State == api.StateEnded && info.Activity != nil {
		stopped := p.Exit != nil && (p.Exit.EndedBy == api.EndedByStop || p.Exit.EndedBy == api.EndedByShutdown)
		return !stopped && at.Seen.Seq < info.Activity.Seq
	}
	return false
}

// argvString joins a program's argv for display, quoting arguments that need it.
func argvString(argv []string) string {
	parts := make([]string, len(argv))
	for i, s := range argv {
		if s == "" || strings.ContainsAny(s, " \t\n'\"\\$`") {
			parts[i] = "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		} else {
			parts[i] = s
		}
	}
	return strings.Join(parts, " ")
}
