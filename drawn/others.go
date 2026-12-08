package drawn

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// While a view runs, it watches every session it may see. The attention line in the bar, the '!' key, and the session
// list show the others by what they need (see package sessionstate). When one that is not in front comes to need the
// person (a bell, a notification, an alert hit, an end nobody saw, or a box that waits over it), the terminal's bell
// rings once (Options.BellOthers), a toast at the top right says which session and why, and, with
// Options.BackgroundNotify, a desktop notification does too.

// watchOthers follows the events of all sessions until the stream ends.
func (v *view) watchOthers(es wisp.EventStream) {
	all := map[api.ID]api.SessionInfo{}
	marked := map[api.ID]bool{}
	synced := false
	var lastSig string
	check := func(id api.ID) bool {
		in, ok := all[id]
		if !ok || in.Over != nil && in.Over.Under != nil {
			return true // boxes show over their session; the one underneath is what needs the person
		}
		needs := attentionDue(in, all)
		was := marked[id]
		marked[id] = needs
		if !synced || !needs || was {
			return true
		}
		v.mu.Lock()
		front := v.memberIDs[v.frontShared]
		v.mu.Unlock()
		if id == front {
			return true
		}
		out, word := v.othersBytes(in, all), attentionWord(in, all)
		select {
		case v.later <- func(v *view) {
			v.pending = append(v.pending, out...)
			v.showToast(in, word)
		}:
			return true
		case <-v.ctx.Done():
			return false
		}
	}
	// publish hands the view the sessions as they are now.
	publish := func() bool {
		if !synced {
			return true
		}
		now := time.Now()
		list := make([]other, 0, len(all))
		var sig strings.Builder
		for _, in := range all {
			if in.Over != nil && in.Over.Under != nil {
				continue
			}
			o := other{info: in, boxWaits: boxWaits(in, all)}
			o.state = sessionstate.Of(in, o.boxWaits, now, v.o.Glyphs == "ascii")
			list = append(list, o)
		}
		sortOthers(list)
		for _, o := range list {
			fmt.Fprintf(&sig, "%s %d %s %s %v %s|", o.info.ID, o.info.Number, o.info.Name, o.state.Word, o.state.Needs,
				o.info.Meta["env"])
		}
		// The view takes the newest list with each frame; it draws a frame for it only when what the bar shows of
		// it changed.
		v.mu.Lock()
		v.othersShared = list
		v.mu.Unlock()
		if sig.String() != lastSig {
			lastSig = sig.String()
			v.wakeUp()
		}
		return true
	}
	for {
		f, err := es.Recv(v.ctx)
		if err != nil {
			return
		}
		ok := true
		switch f := f.(type) {
		case api.Synced:
			synced = true
			ok = publish()
		case api.Resync:
			// The stream starts over with every session: what it knew may be gone.
			clear(all)
			clear(marked)
			synced = false
		case api.Gone:
			delete(all, f.ID)
			delete(marked, f.ID)
			ok = publish()
		case api.Upsert:
			in := all[f.ID]
			mergeInfo(&in, f.Session)
			in.ID = f.ID
			all[f.ID] = in
			ok = check(f.ID)
			// A box's own news may make the session underneath wait for the person.
			if ok && in.Over != nil && in.Over.Under != nil {
				ok = check(in.Over.Under.Session)
			}
			ok = ok && publish()
		}
		if !ok {
			return
		}
	}
}

// othersBytes is what the terminal gets when another session comes to need the person.
func (v *view) othersBytes(in api.SessionInfo, all map[api.ID]api.SessionInfo) []byte {
	var out []byte
	if v.o.BellOthers && v.o.Withhold&PassBell == 0 {
		out = append(out, '\a')
	}
	if v.o.BackgroundNotify && v.o.Withhold&PassNotifications == 0 {
		who := "#" + strconv.Itoa(in.Number)
		if in.Name != "" {
			who += " " + noteField(in.Name)
		}
		out = fmt.Appendf(out, "\x1b]777;notify;wisp;%s: %s\x1b\\", who, attentionWord(in, all))
	}
	return out
}

// attentionDue reports a bell, notification, or alert hit nobody acknowledged, an end nobody saw, or a box that
// waits over the session: what rings the bell. The attention line also counts the other states that need the person,
// such as a failed command, which ring nothing.
func attentionDue(in api.SessionInfo, all map[api.ID]api.SessionInfo) bool {
	if a := in.Attention; a != nil {
		if a.Bells > a.Seen.Bells || a.Notifications > a.Seen.Notifications || a.Hit > a.Seen.Hit {
			return true
		}
		if p := in.Process; p != nil && !running(in) && in.Activity != nil && a.Seen.Seq < in.Activity.Seq {
			// A session someone stopped, or the server's shutdown or a replace ended, needs nobody.
			quiet := p.Exit != nil && (p.Exit.EndedBy == api.EndedByStop || p.Exit.EndedBy == api.EndedByShutdown ||
				p.Exit.EndedBy == api.EndedByReplace)
			if !quiet {
				return true
			}
		}
	}
	return boxWaits(in, all)
}

// boxWaits reports a running box over in that takes the keyboard and has no writer yet.
func boxWaits(in api.SessionInfo, all map[api.ID]api.SessionInfo) bool {
	if in.Over == nil {
		return false
	}
	for _, id := range in.Over.Boxes {
		b := all[id]
		if b.Over != nil && b.Over.Under != nil && b.Over.Under.Grab != api.GrabNever && running(b) &&
			(b.Clients == nil || b.Clients.Writer == nil) {
			return true
		}
	}
	return false
}

// attentionWord says why a session needs the person, in the words of the launcher's state column.
func attentionWord(in api.SessionInfo, all map[api.ID]api.SessionInfo) string {
	return noteField(sessionstate.Of(in, boxWaits(in, all), time.Now(), false).Word)
}
