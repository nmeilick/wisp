// Package sessionstate says in one word what a session is doing and how urgently it needs the person, the same way
// in the launcher, the drawn view's bar and attention line, and its notifications.
package sessionstate

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nmeilick/wisp/api"
)

// Rank orders states by urgency: lower ranks need the person sooner.
type Rank uint8

// Ranks, most urgent first.
const (
	RankPassword  Rank = iota // the program reads a password
	RankApprove               // an assistant's suggestion waits for approval
	RankBox                   // a box over the session waits for the keyboard
	RankAlert                 // an alert hit, notification, or bell nobody saw
	RankFailed                // the program failed or was lost
	RankCmdFailed             // the shell's last command failed
	RankPrompt                // the shell is back at its prompt
	RankRunning               // the program runs
	RankQuiet                 // the program runs but its screen has not changed for a while
	RankEnded                 // the program ended normally or was stopped
)

// Tones of a state: only exceptions have one.
const (
	ToneAttention = "attention"
	ToneError     = "error"
	ToneMuted     = "muted"
)

// QuietAfter is how long a running session's screen stays unchanged before it counts as quiet.
const QuietAfter = time.Minute

// MaxLabelBytes bounds an alert's name in a state word.
const MaxLabelBytes = 12

// State is what a session is doing, in one word.
type State struct {
	// Word is the state as people read it: "password?", "approve?", "box waits", an alert's name, "notify", "bell",
	// "failed 1", "failed SIGKILL", "lost", "cmd ✗ 2", "prompt", "running", "quiet 5m", "done", or "stopped".
	Word string
	Rank Rank
	// Tone is ToneAttention, ToneError, ToneMuted, or empty for plain.
	Tone string
	// Needs reports that the session needs the person: what the attention line counts and "!" jumps to.
	Needs bool
}

// Of returns the state of in. boxWaits reports a box over in that waits for the keyboard; ascii writes words in
// ASCII only ("cmd x 2").
func Of(in api.SessionInfo, boxWaits bool, now time.Time, ascii bool) State {
	st := of(in, boxWaits, now, ascii)
	if a := in.Attention; boxWaits || a != nil && (a.Hit > a.Seen.Hit || a.Notifications > a.Seen.Notifications ||
		a.Bells > a.Seen.Bells) {
		st.Needs = true
	}
	return st
}

func of(in api.SessionInfo, boxWaits bool, now time.Time, ascii bool) State {
	end := EndWord(in)
	running := Running(in)
	a := in.Attention
	unseenEnd := false
	if a != nil && !running && in.Process != nil && in.Activity != nil && a.Seen.Seq < in.Activity.Seq {
		// A session someone stopped, or the server's shutdown or a replace ended, needs nobody.
		e := in.Process.Exit
		unseenEnd = e == nil || e.EndedBy != api.EndedByStop && e.EndedBy != api.EndedByShutdown &&
			e.EndedBy != api.EndedByReplace
	}
	switch {
	case strings.HasPrefix(end, "failed") || end == "lost":
		return State{Word: end, Rank: RankFailed, Tone: ToneError, Needs: unseenEnd}
	case running && in.Terminal != nil && in.Terminal.HiddenInput != nil && *in.Terminal.HiddenInput:
		return State{Word: "password?", Rank: RankPassword, Tone: ToneAttention, Needs: true}
	case running && a != nil && a.Assistant.Suggestion != nil:
		return State{Word: "approve?", Rank: RankApprove, Tone: ToneAttention, Needs: true}
	case boxWaits:
		return State{Word: "box waits", Rank: RankBox, Tone: ToneAttention, Needs: true}
	}
	if a != nil {
		word := ""
		switch {
		case a.Hit > a.Seen.Hit:
			word = "hit"
			if len(a.HitAlerts) > 0 {
				word = label(a.HitAlerts[0])
			}
		case a.Notifications > a.Seen.Notifications:
			word = "notify"
		case a.Bells > a.Seen.Bells:
			word = "bell"
		}
		if word != "" {
			return State{Word: word, Rank: RankAlert, Tone: ToneAttention, Needs: true}
		}
	}
	if !running {
		return State{Word: end, Rank: RankEnded, Tone: ToneMuted, Needs: unseenEnd}
	}
	if sh := in.Shell; sh != nil && sh.State != api.ShellRunning && sh.LastExit != nil && *sh.LastExit != 0 {
		mark := "✗"
		if ascii {
			mark = "x"
		}
		unseen := a != nil && in.Activity != nil && a.Seen.Seq < in.Activity.Seq
		return State{Word: "cmd " + mark + " " + strconv.Itoa(*sh.LastExit), Rank: RankCmdFailed, Tone: ToneError,
			Needs: unseen}
	}
	if sh := in.Shell; sh != nil && sh.State == api.ShellPrompt {
		return State{Word: "prompt", Rank: RankPrompt}
	}
	if in.Activity == nil || in.Activity.LastText.IsZero() || now.Sub(in.Activity.LastText) < QuietAfter {
		return State{Word: "running", Rank: RankRunning}
	}
	return State{Word: "quiet " + Age(now.Sub(in.Activity.LastText)), Rank: RankQuiet, Tone: ToneMuted}
}

// label returns an alert's name for a state word: without control characters, cut to MaxLabelBytes.
func label(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > MaxLabelBytes {
		s = strings.ToValidUTF8(s[:MaxLabelBytes], "")
	}
	return s
}

// Running reports whether a session's program runs (or has not reported yet).
func Running(in api.SessionInfo) bool {
	return in.Process == nil || in.Process.State == api.StateRunning || in.Process.State == api.StatePending
}

// EndWord says how a session ended: "failed N", "failed SIGNAL", "stopped", "done", or "lost"; "" while it runs.
func EndWord(in api.SessionInfo) string {
	p := in.Process
	if p == nil || Running(in) {
		return ""
	}
	if p.State == api.StateLost {
		return "lost"
	}
	switch e := p.Exit; {
	case e == nil:
		return "done"
	case e.EndedBy == api.EndedByStop:
		return "stopped"
	case e.Signal != "":
		return "failed " + label(e.Signal)
	case e.Code != nil && *e.Code != 0:
		return "failed " + strconv.Itoa(*e.Code)
	}
	return "done"
}

// Age is a duration in its largest whole unit: 42s, 3m, 5h, 2d.
func Age(d time.Duration) string {
	secs := int64(max(d, 0) / time.Second)
	switch {
	case secs < 60:
		return fmt.Sprintf("%ds", secs)
	case secs < 3600:
		return fmt.Sprintf("%dm", secs/60)
	case secs < 86400:
		return fmt.Sprintf("%dh", secs/3600)
	}
	return fmt.Sprintf("%dd", secs/86400)
}
