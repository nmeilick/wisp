package lua

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	rt "github.com/arnodel/golua/runtime"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/reopen"
	"github.com/nmeilick/wisp/internal/sessionstate"
)

// Launcher is what the built-in launcher needs from its host besides the service: facts about the terminal it runs
// in, and the actions that hand the terminal to something else. The drawn view implements it.
//
// Info, LastDetached, Entries, and Quit are called on the runtime's goroutine and must not block. The other methods
// run in their own goroutine while the launcher's callback waits; each returns once the terminal is the launcher's
// again.
type Launcher interface {
	Info() LauncherInfo
	// LastDetached lists the numbers ("#3") of the sessions this terminal was attached to, most recent first.
	LastDetached() []string
	// Attach shows a session (by ID) or a group (by name, with Group set) with the terminal's keyboard until it
	// detaches or ends, and says how that ended.
	Attach(ctx context.Context, ref string, o AttachRequest) (Outcome, error)
	// NewShell starts a shell session and returns its ID.
	NewShell(ctx context.Context) (api.ID, error)
	// Copy copies a session's screen to the person's clipboard.
	Copy(ctx context.Context, id api.ID) error
	// History shows a session's history in a pager.
	History(ctx context.Context, id api.ID) error
	// Play plays a recording file in the terminal and returns its exit code.
	Play(ctx context.Context, path string) (int, error)
	// Entries lists what the start file can start.
	Entries() ([]StartEntry, error)
	// Start starts a start file entry in the background and returns its exit code.
	Start(ctx context.Context, id string) (int, error)
	// Quit ends the launcher with an exit code once the current callback returns.
	Quit(code int)
	// Pick shows the view's palette with the items to choose from; the choice runs the launcher's action
	// p.Action with the item's ID as the event's arg (see Runtime.RunAction). It returns at once.
	Pick(p PickRequest) error
}

// PickRequest is a list for the view's palette to choose from (Launcher.Pick).
type PickRequest struct {
	Title  string
	Items  []PickItem
	Action string
}

// PickItem is one choice of a PickRequest: its ID, the label the palette shows and searches, and a hint at the right.
type PickItem struct {
	ID, Label, Hint string
}

// maxPickItems bounds a PickRequest.
const maxPickItems = 1000

// LauncherInfo describes the terminal the launcher runs in.
type LauncherInfo struct {
	// Only is the number of the one session the launcher shows (attach -r), or 0 for all.
	Only int
	// Self is the session this terminal is, when the launcher runs inside one.
	Self api.ID
	// NoKeys shows the sessions without acting on keys, except the detach key.
	NoKeys bool
	// DetachKey is the key that detaches, as the view names keys ("Ctrl-q").
	DetachKey string
	// Nested is the number of the session this terminal runs in, to warn about nested attaches; 0 when none.
	Nested int
	// ASCII writes state words in ASCII only ("cmd x 1" rather than "cmd ✗ 1").
	ASCII bool
	// ProdEnv lists the values of the "env" meta key that mark a production session.
	ProdEnv []string
}

// AttachRequest says how Launcher.Attach attaches.
type AttachRequest struct {
	Group bool // ref names a group
	Force bool // take the keyboard from another client
}

// Outcome is how an attach ended: Kind "detached", "exited", "taken", "refused", "switch_session" (Text names the
// session number or "group:NAME" to show next), or another word with Text explaining it.
type Outcome struct {
	Kind string
	Text string
}

// StartEntry is an ID or group of the start file.
type StartEntry struct {
	ID    string
	Group bool
}

// launcherState is what the launcher's Go side remembers between calls.
type launcherState struct {
	byNumber map[int64]api.SessionInfo
	refusals map[int64]string
}

const (
	maxRefusals   = 16
	maxMetaBytes  = 32
	selfLabel     = "(this terminal)"
	maxRemoveMany = 1024
)

// openLauncher installs the launcher table, which only the built-in launcher gets.
func (x *Runtime) openLauncher() {
	x.launcher = &launcherState{byNumber: map[int64]api.SessionInfo{}, refusals: map[int64]string{}}
	l := x.r.NewTable()
	info := x.cfg.Launcher.Info()
	it := x.r.NewTable()
	if info.Only > 0 {
		setField(x.r, it, "only", rt.IntValue(int64(info.Only)))
	}
	if last := x.cfg.Launcher.LastDetached(); len(last) > 0 {
		if n, err := strconv.ParseInt(strings.TrimPrefix(last[0], "#"), 10, 64); err == nil {
			setField(x.r, it, "last_detached", rt.IntValue(n))
		}
	}
	setField(x.r, it, "no_keys", rt.BoolValue(info.NoKeys))
	setField(x.r, it, "detach_key", rt.StringValue(info.DetachKey))
	setField(x.r, it, "max_name", rt.IntValue(api.MaxNameBytes))
	if info.Nested > 0 {
		setField(x.r, it, "nested", rt.IntValue(int64(info.Nested)))
	}
	setField(x.r, l, "info", rt.TableValue(it))
	for _, f := range []struct {
		name string
		fn   rt.GoFunctionFunc
		n    int
	}{
		{"sessions", x.launcherSessions, 0},
		{"groups", x.launcherGroups, 0},
		{"ack", x.launcherAck, 1},
		{"stop", x.launcherStop, 1},
		{"remove", x.launcherRemove, 1},
		{"remove_many", x.launcherRemoveMany, 1},
		{"rename", x.launcherRename, 2},
		{"restart", x.launcherRestart, 1},
		{"new_shell", x.launcherNewShell, 0},
		{"copy", x.launcherCopy, 1},
		{"record_path", x.launcherRecordPath, 1},
		{"attach", x.launcherAttach, 2},
		{"history", x.launcherHistory, 1},
		{"start", x.launcherStart, 1},
		{"play", x.launcherPlay, 1},
		{"entries", x.launcherEntries, 0},
		{"choose", x.launcherChoose, 1},
		{"quit", x.launcherQuit, 1},
		{"clock", x.luaNow, 0},
		{"window", x.luaWindow, 0},
		{"width", x.luaWidth, 1},
		{"icon", x.luaIcon, 1},
		{"filter", x.launcherFilter, 2},
		{"refusal", x.launcherRefusal, 1},
		{"pick", x.launcherPick, 4},
	} {
		x.setFn(l, f.name, f.fn, f.n, false)
	}
	setField(x.r, x.r.GlobalEnv(), "launcher", rt.TableValue(l))
}

// launcherAct finds a session the last listing showed and authorizes an action on it; it returns the failure values
// when the authorizer refuses.
func (x *Runtime) launcherAct(c *rt.GoCont, i int, a api.Action) (api.SessionInfo, []rt.Value, error) {
	n, err := c.IntArg(i)
	if err != nil {
		return api.SessionInfo{}, nil, err
	}
	s, ok := x.launcher.byNumber[n]
	if !ok {
		return s, fail("no_session", fmt.Sprintf("no session #%d", n)), nil
	}
	if x.cfg.Service == nil {
		return s, fail("unsupported", "the launcher has no service"), nil
	}
	if err := x.authorize(x.ctx, a, api.Target{Session: s.ID, Group: s.Group}); err != nil {
		return s, failErr(err), nil
	}
	return s, nil, nil
}

func (x *Runtime) launcherSessions(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if x.cfg.Service == nil {
		return c.PushingNext(x.r, fail("unsupported", "the launcher has no service")...), nil
	}
	svc := x.cfg.Service
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		list, err := svc.List(ctx, api.Filter{})
		if err == nil {
			list = slices.DeleteFunc(list, func(s api.SessionInfo) bool {
				return x.authorize(ctx, api.ActionStatus, api.Target{Session: s.ID, Group: s.Group}) != nil
			})
		}
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			return x.launcherList(list)
		}
	})
}

// launcherList builds the launcher's session tables, newest first, and remembers the sessions by number.
func (x *Runtime) launcherList(list []api.SessionInfo) []rt.Value {
	slices.SortFunc(list, func(a, b api.SessionInfo) int { return b.Number - a.Number })
	clear(x.launcher.byNumber)
	out := x.r.NewTable()
	x.markArray(out)
	now := x.clock.Now()
	info := x.cfg.Launcher.Info()
	waits := boxesWaiting(list)
	numbers := make(map[api.ID]int, len(list))
	for _, s := range list {
		numbers[s.ID] = s.Number
	}
	for i, s := range list {
		x.launcher.byNumber[int64(s.Number)] = s
		t := x.launcherSession(s, waits[s.ID], now, info)
		if label, auto := sessionLabel(s, numbers); label != "" {
			setField(x.r, t, "label", rt.StringValue(label))
			setField(x.r, t, "label_w", rt.IntValue(int64(x.width(label))))
			setField(x.r, t, "label_auto", rt.BoolValue(auto))
		}
		x.r.SetTable(out, rt.IntValue(int64(i+1)), rt.TableValue(t))
	}
	last := x.r.NewTable()
	x.markArray(last)
	for i, ref := range x.cfg.Launcher.LastDetached() {
		x.r.SetTable(last, rt.IntValue(int64(i+1)), rt.StringValue(ref))
	}
	return []rt.Value{rt.TableValue(out), rt.TableValue(last)}
}

// sessionLabel is what the NAME column shows for a session: its name, else what it is: "box of #N" for a box, or
// its program's name. auto reports a label that is not the session's own name.
func sessionLabel(s api.SessionInfo, numbers map[api.ID]int) (label string, auto bool) {
	if s.Name != "" {
		return s.Name, false
	}
	if s.Over != nil && s.Over.Under != nil {
		if n, ok := numbers[s.Over.Under.Session]; ok {
			return "box of #" + strconv.Itoa(n), true
		}
		return "box", true
	}
	if p := s.Process; p != nil && len(p.Argv) > 0 {
		prog := p.Argv[0]
		if i := strings.LastIndexAny(prog, `/\`); i >= 0 {
			prog = prog[i+1:]
		}
		return strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, prog), true
	}
	return "", false
}

// launcherSession is one session as the launcher shows it: the numbers it needs and the words the list shows.
// boxWaits reports a box over the session that waits for the keyboard.
func (x *Runtime) launcherSession(s api.SessionInfo, boxWaits bool, now time.Time, info LauncherInfo) *rt.Table {
	r := x.r
	t := r.NewTable()
	str := func(k, v string) {
		if v != "" {
			setField(r, t, k, rt.StringValue(v))
		}
	}
	num := func(k string, v int64) { setField(r, t, k, rt.IntValue(v)) }
	flag := func(k string, v bool) { setField(r, t, k, rt.BoolValue(v)) }
	num("id", int64(s.Number))
	str("sid", string(s.ID))
	str("name", s.Name)
	num("name_w", int64(x.width(s.Name)))
	state := string(api.StateRunning)
	started := s.Created
	if p := s.Process; p != nil {
		state = string(p.State)
		str("transport", string(p.Transport))
		if p.PID > 0 {
			num("pid", int64(p.PID))
		}
		// The launcher's list prints the command of every session, even a bridge's empty one.
		setField(r, t, "command", rt.StringValue(commandText(p.Argv)))
		str("cwd", p.Dir)
		if !p.Started.IsZero() {
			started = p.Started
		}
		if p.Exit != nil && p.Exit.EndedBy != "" {
			str("ended_by", string(p.Exit.EndedBy))
		}
	}
	str("state", state)
	if s.Policy != nil {
		flag("read_only", s.Policy.ReadOnly)
	}
	if cl := s.Clients; cl != nil {
		num("viewers", int64(cl.Viewers))
		if w := cl.Writer; w != nil {
			label := w.Label
			if label == "" {
				label = "attached"
			}
			str("writer", label)
			num("writer_w", int64(x.width(label)))
		}
	}
	if term := s.Terminal; term != nil {
		num("history_rows", term.History)
		num("cols", int64(term.Cols))
		num("rows", int64(term.Rows))
		str("title", term.Title)
		if term.Dir != nil {
			str("cwd", term.Dir.Path)
		}
	}
	if rec := s.Recording; rec != nil {
		flag("recording", rec.Active)
		num("recording_segments", int64(rec.Segments))
	}
	unseenNotify := false
	if a := s.Attention; a != nil {
		unseenNotify = a.Notifications > a.Seen.Notifications
		if n := a.Notification; n != nil {
			nt := r.NewTable()
			setField(r, nt, "title", rt.StringValue(n.Title))
			setField(r, nt, "text", rt.StringValue(n.Text))
			setField(r, t, "notification", rt.TableValue(nt))
		}
		num("bell_count", int64(a.Bells))
		num("notification_count", int64(a.Notifications))
		num("hit_seq", int64(a.Hit))
	}
	flag("unseen_notify", unseenNotify)
	if len(s.Meta) > 0 {
		mt := r.NewTable()
		for k, v := range s.Meta {
			setField(r, mt, k, rt.StringValue(v))
		}
		setField(r, t, "meta", rt.TableValue(mt))
	}
	env, host := metaWord(s.Meta["env"]), metaWord(s.Meta["host"])
	str("env", env)
	str("host", host)
	flag("prod", env != "" && slices.ContainsFunc(info.ProdEnv, func(e string) bool { return strings.EqualFold(env, e) }))
	ss := sessionstate.Of(s, boxWaits, now, info.ASCII)
	setField(r, t, "word", rt.StringValue(ss.Word))
	num("word_w", int64(x.width(ss.Word)))
	num("rank", int64(ss.Rank))
	str("tone", ss.Tone)
	flag("needs", ss.Needs)
	if started.IsZero() {
		str("age", "-")
	} else {
		str("age", sessionstate.Age(now.Sub(started)))
	}
	flag("self", info.Self != "" && s.ID == info.Self)
	str("group", s.Group)
	str("member", s.Member)
	if state != string(api.StateRunning) && state != string(api.StatePending) {
		ended := "ended"
		if s.Process != nil && s.Process.Exit != nil {
			if e := s.Process.Exit; e.Code != nil {
				ended = fmt.Sprintf("exited %d", *e.Code)
			} else if e.Signal != "" {
				ended = "killed " + e.Signal
			}
		}
		str("ended", ended)
	}
	if s.Activity != nil {
		num("seq", int64(s.Activity.Seq))
	}
	return t
}

// metaWord is a meta value as the list shows it: one line without control characters, cut to maxMetaBytes.
func metaWord(v string) string {
	v = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, v))
	if len(v) > maxMetaBytes {
		v = strings.ToValidUTF8(v[:maxMetaBytes], "")
	}
	return v
}

// boxesWaiting returns the sessions with a running box over them that takes the keyboard and has no writer yet.
func boxesWaiting(all []api.SessionInfo) map[api.ID]bool {
	waits := map[api.ID]bool{}
	for _, b := range all {
		if b.Over == nil || b.Over.Under == nil {
			continue
		}
		running := b.Process != nil && b.Process.State == api.StateRunning
		if running && b.Over.Under.Grab != api.Grab("never") && (b.Clients == nil || b.Clients.Writer == nil) {
			waits[b.Over.Under.Session] = true
		}
	}
	return waits
}

// commandText is a command line with the arguments that need it quoted for a shell; control characters and bytes
// that are not UTF-8 are shown escaped.
func commandText(argv []string) string {
	var b strings.Builder
	for i, arg := range argv {
		if b.Len() > 512 {
			break
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		if plainArg(arg) {
			b.WriteString(arg)
			continue
		}
		b.WriteByte('\'')
		for j := 0; j < len(arg); {
			r, size := utf8.DecodeRuneInString(arg[j:])
			switch {
			case r == utf8.RuneError && size <= 1, unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
				for _, c := range []byte(arg[j : j+size]) {
					fmt.Fprintf(&b, "\\x%02x", c)
				}
			case r == '\'':
				b.WriteString(`'\''`)
			default:
				b.WriteString(arg[j : j+size])
			}
			j += size
		}
		b.WriteByte('\'')
	}
	return b.String()
}

func plainArg(arg string) bool {
	if arg == "" {
		return false
	}
	for _, r := range arg {
		if r >= 0x80 {
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == utf8.RuneError {
				return false
			}
			continue
		}
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,+@%", r)) {
			return false
		}
	}
	return true
}

func (x *Runtime) launcherGroups(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if x.cfg.Service == nil {
		return c.PushingNext(x.r, fail("unsupported", "the launcher has no service")...), nil
	}
	svc := x.cfg.Service
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		groups, err := svc.Groups(ctx)
		if err == nil {
			groups = slices.DeleteFunc(groups, func(g api.GroupInfo) bool {
				return x.authorize(ctx, api.ActionStatus, api.Target{Group: g.Name}) != nil
			})
		}
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			out := x.r.NewTable()
			x.markArray(out)
			for i, g := range groups {
				x.r.SetTable(out, rt.IntValue(int64(i+1)), rt.TableValue(x.launcherGroup(g)))
			}
			return ok1(rt.TableValue(out))
		}
	})
}

func (x *Runtime) launcherGroup(g api.GroupInfo) *rt.Table {
	r := x.r
	gt := r.NewTable()
	setField(r, gt, "name", rt.StringValue(g.Name))
	setField(r, gt, "name_w", rt.IntValue(int64(x.width(g.Name))))
	setField(r, gt, "implicit", rt.BoolValue(!g.Declared))
	setField(r, gt, "attaches", rt.IntValue(int64(g.State.Displays)))
	setField(r, gt, "specs", rt.IntValue(int64(len(g.Members))))
	ss := r.NewTable()
	x.markArray(ss)
	running := int64(0)
	for j, m := range g.Sessions {
		mt := r.NewTable()
		setField(r, mt, "id", rt.IntValue(int64(m.Number)))
		setField(r, mt, "member", rt.StringValue(m.Member))
		setField(r, mt, "state", rt.StringValue(string(m.State)))
		r.SetTable(ss, rt.IntValue(int64(j+1)), rt.TableValue(mt))
		if m.State == api.StateRunning {
			running++
		}
	}
	setField(r, gt, "sessions", rt.TableValue(ss))
	setField(r, gt, "running", rt.IntValue(running))
	return gt
}

// launcherAck is launcher.ack(session): it acknowledges what the launcher showed of a session, the counters in the
// table launcher.sessions gave.
func (x *Runtime) launcherAck(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	tb, err := c.TableArg(0)
	if err != nil {
		return nil, errors.New("launcher.ack takes a session as launcher.sessions gives it")
	}
	n, _ := field(tb, "id").TryInt()
	s, known := x.launcher.byNumber[n]
	switch {
	case !known:
		return c.PushingNext(x.r, fail("no_session", fmt.Sprintf("no session #%d", n))...), nil
	case x.cfg.Service == nil:
		return c.PushingNext(x.r, fail("unsupported", "the launcher has no service")...), nil
	}
	if err := x.authorize(x.ctx, api.ActionAck, api.Target{Session: s.ID, Group: s.Group}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	a := ackFrom(tb)
	sess := x.cfg.Service.Session(s.ID)
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		_, err := sess.Ack(ctx, a)
		return doneValues(err)
	})
}

// launcherSessionCall is the shape of the launcher functions that take a session number and call one method.
func (x *Runtime) launcherSessionCall(t *rt.Thread, c *rt.GoCont, a api.Action,
	call func(ctx context.Context, s api.SessionInfo) func() []rt.Value) (rt.Cont, error) {
	s, f, err := x.launcherAct(c, 0, a)
	if err != nil {
		return nil, err
	}
	if f != nil {
		return c.PushingNext(x.r, f...), nil
	}
	return x.await(t, c, func(ctx context.Context) func() []rt.Value { return call(ctx, s) })
}

func (x *Runtime) launcherStop(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	svc := x.cfg.Service
	return x.launcherSessionCall(t, c, api.ActionStop, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		return doneValues(svc.Session(s.ID).Stop(ctx, api.StopOptions{}))
	})
}

func (x *Runtime) launcherRemove(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	svc := x.cfg.Service
	return x.launcherSessionCall(t, c, api.ActionRemove, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		return doneValues(svc.Session(s.ID).Remove(ctx, api.RemoveOptions{}))
	})
}

// launcherRemoveMany is launcher.remove_many({id, ...}): it removes sessions and returns how many went.
func (x *Runtime) launcherRemoveMany(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	tb, err := c.TableArg(0)
	if err != nil {
		return nil, errors.New("launcher.remove_many takes a table of session ids")
	}
	var ids []api.ID
	for i := int64(1); i <= min(tb.Len(), maxRemoveMany); i++ {
		n, ok := tb.Get(rt.IntValue(i)).TryInt()
		s, known := x.launcher.byNumber[n]
		if !ok || !known {
			continue
		}
		if x.authorize(x.ctx, api.ActionRemove, api.Target{Session: s.ID, Group: s.Group}) == nil {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) == 0 || x.cfg.Service == nil {
		return c.PushingNext1(x.r, rt.IntValue(0)), nil
	}
	svc := x.cfg.Service
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		removed := 0
		var last error
		for _, id := range ids {
			if err := svc.Session(id).Remove(ctx, api.RemoveOptions{}); err != nil {
				last = err
			} else {
				removed++
			}
		}
		return func() []rt.Value {
			if removed == 0 && last != nil {
				return failErr(last)
			}
			return ok1(rt.IntValue(int64(removed)))
		}
	})
}

func (x *Runtime) launcherRename(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	name, err := stringArg(c, 1)
	if err != nil {
		return nil, err
	}
	if name != "" {
		if err := api.CheckName(name); err != nil {
			return c.PushingNext(x.r, fail("bad_name", err.Error())...), nil
		}
	}
	svc := x.cfg.Service
	return x.launcherSessionCall(t, c, api.ActionRename, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		_, err := svc.Session(s.ID).Patch(ctx, api.SessionPatch{Name: api.Some(name)})
		return doneValues(err)
	})
}

// launcherRestart is launcher.restart(id): it runs an ended session's program again in the same session and returns
// its number.
func (x *Runtime) launcherRestart(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	svc := x.cfg.Service
	return x.launcherSessionCall(t, c, api.ActionRespawn, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		info, err := svc.Session(s.ID).Respawn(ctx, api.RespawnOptions{})
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			return ok1(rt.IntValue(int64(info.Number)))
		}
	})
}

func (x *Runtime) launcherNewShell(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	if err := x.authorize(x.ctx, api.ActionSpawn, api.Target{}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	l, svc := x.cfg.Launcher, x.cfg.Service
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		id, err := l.NewShell(ctx)
		number := 0
		if err == nil && svc != nil {
			if info, serr := svc.Session(id).Status(ctx); serr == nil {
				number = info.Number
			}
		}
		return func() []rt.Value {
			if err != nil {
				return failErr(err)
			}
			return ok1(rt.IntValue(int64(number)))
		}
	})
}

func (x *Runtime) launcherCopy(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	l := x.cfg.Launcher
	return x.launcherSessionCall(t, c, api.ActionRead, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		return doneValues(l.Copy(ctx, s.ID))
	})
}

func (x *Runtime) launcherHistory(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	l := x.cfg.Launcher
	return x.launcherSessionCall(t, c, api.ActionRead, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		return doneValues(l.History(ctx, s.ID))
	})
}

// launcherRecordPath is launcher.record_path(id): the file of the session's latest recording segment.
func (x *Runtime) launcherRecordPath(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	svc := x.cfg.Service
	return x.launcherSessionCall(t, c, api.ActionRead, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
		rec, err := svc.Session(s.ID).Recording(ctx)
		return func() []rt.Value {
			switch {
			case err != nil:
				return failErr(err)
			case len(rec.Segments) > 0:
				return ok1(rt.StringValue(rec.Segments[len(rec.Segments)-1].Path))
			}
			return fail("no_recording", "the session has no recording file")
		}
	})
}

// launcherAttach is launcher.attach(id_or_group, {group = bool, force = bool}): it hands the terminal to an attach
// and returns {kind = ..., text = ...} once the launcher has it back.
func (x *Runtime) launcherAttach(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	var o AttachRequest
	if c.NArgs() > 1 && !c.Arg(1).IsNil() {
		opts, err := c.TableArg(1)
		if err != nil {
			return nil, err
		}
		o.Group, o.Force = field(opts, "group").AsBool(), field(opts, "force").AsBool()
	}
	l := x.cfg.Launcher
	attach := func(ref string) func(ctx context.Context) func() []rt.Value {
		return func(ctx context.Context) func() []rt.Value {
			out, err := l.Attach(ctx, ref, o)
			return func() []rt.Value {
				if err != nil {
					return failErr(err)
				}
				tb := x.r.NewTable()
				setField(x.r, tb, "kind", rt.StringValue(out.Kind))
				setField(x.r, tb, "text", rt.StringValue(out.Text))
				return ok1(rt.TableValue(tb))
			}
		}
	}
	if !o.Group {
		return x.launcherSessionCall(t, c, api.ActionRead, func(ctx context.Context, s api.SessionInfo) func() []rt.Value {
			return attach(string(s.ID))(ctx)
		})
	}
	name, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if err := x.authorize(x.ctx, api.ActionRead, api.Target{Group: name}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	return x.await(t, c, attach(name))
}

func (x *Runtime) launcherStart(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	id, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	if err := x.authorize(x.ctx, api.ActionSpawn, api.Target{}); err != nil {
		return c.PushingNext(x.r, failErr(err)...), nil
	}
	l := x.cfg.Launcher
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		return codeValues(l.Start(ctx, id))
	})
}

func (x *Runtime) launcherPlay(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	path, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	l := x.cfg.Launcher
	return x.await(t, c, func(ctx context.Context) func() []rt.Value {
		return codeValues(l.Play(ctx, path))
	})
}

func codeValues(code int, err error) func() []rt.Value {
	return func() []rt.Value {
		if err != nil {
			return failErr(err)
		}
		return ok1(rt.IntValue(int64(code)))
	}
}

func (x *Runtime) launcherEntries(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	entries, err := x.cfg.Launcher.Entries()
	if err != nil {
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue(err.Error())), nil
	}
	out := x.r.NewTable()
	x.markArray(out)
	for i, e := range entries {
		et := x.r.NewTable()
		setField(x.r, et, "id", rt.StringValue(e.ID))
		setField(x.r, et, "group", rt.BoolValue(e.Group))
		x.r.SetTable(out, rt.IntValue(int64(i+1)), rt.TableValue(et))
	}
	return c.PushingNext1(x.r, rt.TableValue(out)), nil
}

// launcherChoose is launcher.choose{title = ..., items = {{id = ..., label = ..., hint = ...}, ...}, action = ...}: it
// shows the view's palette over the items, and the choice runs the action with the item's id as ev.arg.
func (x *Runtime) launcherChoose(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	opts, err := c.TableArg(0)
	if err != nil {
		return nil, err
	}
	var p PickRequest
	if v := field(opts, "title"); !v.IsNil() {
		if p.Title, err = stringValue(v, "title"); err != nil {
			return nil, err
		}
		p.Title = paletteLabel(p.Title)
	}
	if p.Action, err = stringValue(field(opts, "action"), "action"); err != nil {
		return nil, err
	}
	items, ok := field(opts, "items").TryTable()
	if !ok {
		return nil, errors.New("launcher.choose: items must be a table")
	}
	for i := int64(1); ; i++ {
		v := items.Get(rt.IntValue(i))
		if v.IsNil() {
			break
		}
		if len(p.Items) == maxPickItems {
			return nil, fmt.Errorf("launcher.choose: at most %d items", maxPickItems)
		}
		it, ok := v.TryTable()
		if !ok {
			return nil, errors.New("launcher.choose: every item must be a table")
		}
		var e PickItem
		if e.ID, err = stringValue(field(it, "id"), "an item's id"); err != nil {
			return nil, err
		}
		if len(e.ID) > maxIDBytes {
			return nil, errors.New("launcher.choose: an item's id is at most 128 bytes")
		}
		e.Label = e.ID
		if l := field(it, "label"); !l.IsNil() {
			if e.Label, err = stringValue(l, "an item's label"); err != nil {
				return nil, err
			}
		}
		if h := field(it, "hint"); !h.IsNil() {
			if e.Hint, err = stringValue(h, "an item's hint"); err != nil {
				return nil, err
			}
		}
		e.Label, e.Hint = paletteLabel(e.Label), paletteLabel(e.Hint)
		p.Items = append(p.Items, e)
	}
	if err := x.cfg.Launcher.Pick(p); err != nil {
		return c.PushingNext(x.r, rt.NilValue, rt.StringValue(err.Error())), nil
	}
	return c.PushingNext1(x.r, rt.BoolValue(true)), nil
}

func (x *Runtime) launcherQuit(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	code := int64(0)
	if c.NArgs() > 0 && !c.Arg(0).IsNil() {
		var err error
		if code, err = c.IntArg(0); err != nil {
			return nil, err
		}
	}
	x.cfg.Launcher.Quit(int(min(max(code, 0), 255)))
	return c.Next(), nil
}

func (x *Runtime) launcherFilter(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	f, err := stringArg(c, 0)
	if err != nil {
		return nil, err
	}
	text, err := stringArg(c, 1)
	if err != nil {
		return nil, err
	}
	t.RequireCPU(uint64(len(f) * (len(text) + 1)))
	return c.PushingNext1(x.r, rt.BoolValue(matchesFilter(f, text))), nil
}

func (x *Runtime) launcherRefusal(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	n, err := c.IntArg(0)
	if err != nil {
		return nil, err
	}
	if why, ok := x.launcher.refusals[n]; ok {
		return c.PushingNext1(x.r, rt.StringValue(why)), nil
	}
	return c.PushingNext1(x.r, rt.NilValue), nil
}

// placeRef turns the launcher's session number into the session's ID for the view.
func (x *Runtime) placeRef(v rt.Value) (string, int64, bool) {
	if x.launcher == nil || v.Type() != rt.IntType {
		return "", 0, false
	}
	n := v.AsInt()
	s, ok := x.launcher.byNumber[n]
	return string(s.ID), n, ok
}

// noteRefusal remembers why the view would not show session number n, or forgets it when err is nil.
func (l *launcherState) noteRefusal(n int64, err error) {
	if err == nil {
		delete(l.refusals, n)
		return
	}
	if _, ok := l.refusals[n]; !ok && len(l.refusals) >= maxRefusals {
		for k := range l.refusals {
			delete(l.refusals, k)
			break
		}
	}
	l.refusals[n] = err.Error()
}

// matchesFilter is the launcher's filter: a glob ignoring case when it has * or ?, else a substring ignoring case.
func matchesFilter(f, text string) bool {
	if strings.ContainsAny(f, "*?") {
		return globFold(f, text)
	}
	return strings.Contains(strings.ToLower(text), strings.ToLower(f))
}

func globFold(pattern, text string) bool {
	lower := func(b byte) byte {
		if b >= 'A' && b <= 'Z' {
			return b + 'a' - 'A'
		}
		return b
	}
	p, t := 0, 0
	star, starT := -1, 0
	for t < len(text) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || lower(pattern[p]) == lower(text[t])):
			p++
			t++
		case p < len(pattern) && pattern[p] == '*':
			star, starT = p, t
			p++
		case star >= 0:
			p = star + 1
			starT++
			t = starT
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// launcherPick is launcher.pick(sessions, groups, filter, only): the rows the list shows, most urgent first
// ({key =, s =, member = bool} or {key =, g =}), and the column widths and counts ({id, name, state, writer,
// running, need, failed}). A declared group's row sorts by its most urgent member and is followed by the members it
// shows; ties go to the newest session.
func (x *Runtime) launcherPick(t *rt.Thread, c *rt.GoCont) (rt.Cont, error) {
	sessions, err := c.TableArg(0)
	if err != nil {
		return nil, errors.New("launcher.pick takes the sessions and the groups")
	}
	groups, err := c.TableArg(1)
	if err != nil {
		return nil, errors.New("launcher.pick takes the sessions and the groups")
	}
	filter, err := stringArg(c, 2)
	if err != nil {
		return nil, err
	}
	filter = filter[:min(len(filter), 256)]
	only, hasOnly := int64(0), false
	if c.NArgs() > 3 && !c.Arg(3).IsNil() {
		if only, err = c.IntArg(3); err != nil {
			return nil, err
		}
		hasOnly = true
	}
	text := func(t *rt.Table, k string) string { s, _ := field(t, k).TryString(); return s }
	num := func(t *rt.Table, k string) int64 { n, _ := field(t, k).TryInt(); return n }
	type item struct {
		key     rt.Value
		t       *rt.Table
		group   bool
		rank    int64
		number  int64 // a group's newest member
		name    string
		members []item
	}
	byUrgency := func(a, b item) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.number, a.number), strings.Compare(a.name, b.name))
	}
	w := struct{ id, name, state, writer, running, need, failed int64 }{id: 2, state: 5}
	t.RequireCPU(uint64(sessions.Len()+groups.Len()) * 32)
	type groupRank struct{ rank, newest int64 }
	ranks := map[string]groupRank{}
	var shown []item
	for i := int64(1); i <= sessions.Len(); i++ {
		s, ok := sessions.Get(rt.IntValue(i)).TryTable()
		if !ok {
			continue
		}
		id, rank := num(s, "id"), num(s, "rank")
		if text(s, "state") == string(api.StateRunning) {
			w.running++
		}
		if field(s, "needs").AsBool() {
			w.need++
		}
		// A failed command the person saw already is not counted; a failed program always is.
		if rank == int64(sessionstate.RankFailed) || text(s, "tone") == sessionstate.ToneError && field(s, "needs").AsBool() {
			w.failed++
		}
		if g := text(s, "group"); g != "" {
			gr, seen := ranks[g]
			if !seen {
				gr = groupRank{rank: rank, newest: id}
			}
			ranks[g] = groupRank{rank: min(gr.rank, rank), newest: max(gr.newest, id)}
		}
		if hasOnly && id != only {
			continue
		}
		if filter != "" && !slices.ContainsFunc([]string{"name", "label", "command", "cwd", "title"}, func(k string) bool {
			return matchesFilter(filter, text(s, k))
		}) {
			continue
		}
		shown = append(shown, item{key: rt.IntValue(id), t: s, rank: rank, number: id})
	}
	top := shown
	if !hasOnly {
		declared := map[string]*rt.Table{}
		var names []string
		for i := int64(1); i <= groups.Len(); i++ {
			g, ok := groups.Get(rt.IntValue(i)).TryTable()
			name := ""
			if ok {
				name = text(g, "name")
			}
			if !ok || name == "" || field(g, "implicit").AsBool() || declared[name] != nil {
				continue
			}
			declared[name] = g
			names = append(names, name)
		}
		members := map[string][]item{}
		top = nil
		for _, it := range shown {
			if g := text(it.t, "group"); declared[g] != nil {
				members[g] = append(members[g], it)
			} else {
				top = append(top, it)
			}
		}
		for _, name := range names {
			if len(members[name]) == 0 && filter != "" && !matchesFilter(filter, name) {
				continue
			}
			gi := item{key: rt.StringValue("g:" + name), t: declared[name], group: true,
				rank: int64(sessionstate.RankEnded) + 1, name: name, members: members[name]}
			if gr, ok := ranks[name]; ok {
				gi.rank, gi.number = gr.rank, gr.newest
			}
			slices.SortStableFunc(gi.members, byUrgency)
			top = append(top, gi)
		}
	}
	slices.SortStableFunc(top, byUrgency)
	rows := x.r.NewTable()
	x.markArray(rows)
	n := int64(0)
	add := func(it item, member bool) {
		row := x.r.NewTable()
		setField(x.r, row, "key", it.key)
		if it.group {
			setField(x.r, row, "g", rt.TableValue(it.t))
			// The group's row starts its name with a symbol and a space.
			w.name = max(w.name, min(max(num(it.t, "name_w"), 0)+2, 16))
		} else {
			setField(x.r, row, "s", rt.TableValue(it.t))
			s := it.t
			w.id = max(w.id, int64(len(strconv.FormatInt(it.number, 10))))
			nw := max(num(s, "label_w"), 0)
			if member {
				// A member is indented under its group, by its member name when it has no name.
				if text(s, "name") == "" && text(s, "member") != "" {
					nw = int64(x.width(text(s, "member")))
				}
				nw += 2
				setField(x.r, row, "member", rt.BoolValue(true))
			}
			w.name = max(w.name, min(nw, 16))
			w.state = max(w.state, min(max(num(s, "word_w"), 0), 14))
			switch {
			case field(s, "self").AsBool():
				w.writer = max(w.writer, int64(len(selfLabel)))
			case text(s, "writer") != "":
				w.writer = max(w.writer, min(2+max(num(s, "writer_w"), 0), 18))
			case num(s, "viewers") > 0:
				w.writer = max(w.writer, 6)
			}
		}
		n++
		x.r.SetTable(rows, rt.IntValue(n), rt.TableValue(row))
	}
	for _, it := range top {
		add(it, false)
		for _, m := range it.members {
			add(m, true)
		}
	}
	if w.name > 0 {
		w.name = max(w.name, 4)
	}
	if w.writer > 0 {
		w.writer = max(w.writer, int64(len("WRITER")))
	}
	sum := x.r.NewTable()
	for _, f := range []struct {
		k string
		v int64
	}{{"id", w.id}, {"name", w.name}, {"state", w.state}, {"writer", w.writer}, {"running", w.running},
		{"need", w.need}, {"failed", w.failed}} {
		setField(x.r, sum, f.k, rt.IntValue(f.v))
	}
	return c.PushingNext(x.r, rt.TableValue(rows), rt.TableValue(sum)), nil
}

// eventDelay coalesces the launcher's refreshes: a burst of changes runs its daemon_event action once.
const eventDelay = 100 * time.Millisecond

// followSessions runs the launcher's daemon_event action whenever any session changes, so its list stays live.
func (x *Runtime) followSessions(ctx context.Context) {
	if x.cfg.Service == nil {
		return
	}
	es, err := reopen.OpenEvents(ctx, x.cfg.Service, api.EventFilter{Sections: []api.Section{
		api.SectionTop, api.SectionProcess, api.SectionTerminal, api.SectionAttention, api.SectionShell,
		api.SectionClients, api.SectionOver,
	}}, reopen.Options{GiveUp: x.cfg.ReconnectFor})
	if err != nil {
		x.logFailure("opening the events stream", err)
		return
	}
	var pending atomic.Bool
	go func() {
		defer func() { _ = es.Close(context.WithoutCancel(ctx)) }()
		synced := false
		for {
			f, err := es.Recv(ctx)
			if err != nil {
				return
			}
			switch f.(type) {
			case api.Synced:
				// After a resync (the stream opened again), the fresh snapshot may differ: refresh once.
				synced = true
			case api.Resync:
				synced = false
			}
			if !synced || !pending.CompareAndSwap(false, true) {
				continue
			}
			x.clock.AfterFunc(eventDelay, func() {
				pending.Store(false)
				x.post(func() {
					if a, ok := x.actions["daemon_event"]; ok {
						x.invoke("action daemon_event", a.fn, nil, false, nil)
					}
				})
			})
		}
	}()
}
