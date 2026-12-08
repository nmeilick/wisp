package wisptest_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/wisptest"
)

// programEnv makes the test binary act as the program of pty sessions on the real service: it reads its input
// until the terminal closes, so the session runs until the test stops it.
const programEnv = "WISPTEST_CONFORMANCE_PROGRAM"

func TestMain(m *testing.M) {
	if os.Getenv(programEnv) == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// The conformance test runs every scenario against the fake and against a real in-process manager and requires
// the same observations from both, so the fake cannot drift from the server's rules unnoticed.
func TestConformance(t *testing.T) {
	backends := []struct {
		name string
		new  func(t *testing.T, rec recordDir) wisp.Service
	}{
		{"wisptest", func(_ *testing.T, rec recordDir) wisp.Service {
			return wisptest.New(wisptest.Options{RecordDir: rec.dir, AllowOutsideDir: rec.allowOutside})
		}},
		{"service", func(t *testing.T, rec recordDir) wisp.Service {
			var cfg service.Config
			cfg.Session.Record.Dir, cfg.Session.Record.AllowOutsideDir = rec.dir, rec.allowOutside
			s, err := service.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- s.Run(context.Background()) }()
			t.Cleanup(func() {
				s.Close()
				<-done
			})
			return s
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var logs [2][]string
			for i, b := range backends {
				e := &env{t: t, svc: b.new(t, recordDir{}),
					with: func(rec recordDir) wisp.Service { return b.new(t, rec) }}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				e.ctx = ctx
				sc.run(e)
				cancel()
				logs[i] = e.log
			}
			if testing.Verbose() {
				t.Logf("observations:\n%s", strings.Join(logs[1], "\n"))
			}
			if !slices.Equal(logs[0], logs[1]) {
				t.Errorf("the fake and the server disagree:\n%s", diff(logs[0], logs[1]))
			}
		})
	}
}

func diff(fake, real []string) string {
	var b strings.Builder
	for i := 0; i < max(len(fake), len(real)); i++ {
		f, r := "<none>", "<none>"
		if i < len(fake) {
			f = fake[i]
		}
		if i < len(real) {
			r = real[i]
		}
		mark := "  "
		if f != r {
			mark = "≠ "
		}
		fmt.Fprintf(&b, "%swisptest: %s\n  service:  %s\n", mark, f, r)
	}
	return b.String()
}

// env is one backend under one scenario. Scenarios record what they observe with note; setup failures stop the
// test, since a scenario that cannot set up observes nothing comparable.
type env struct {
	t     *testing.T
	ctx   context.Context
	svc   wisp.Service
	with  func(recordDir) wisp.Service // a new service of the same backend with these recording settings
	log   []string
	pings uint64
}

// recordDir is a backend's recording directory, and whether recording paths may lie outside it.
type recordDir struct {
	dir          string
	allowOutside bool
}

func (e *env) note(format string, args ...any) { e.log = append(e.log, fmt.Sprintf(format, args...)) }

func (e *env) must(err error, what string) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("%s: %v", what, err)
	}
}

func (e *env) as(p api.Principal) wisp.Service { return e.svc.(wisp.Scoper).As(p) }

// wire serves the backend on a real local socket and returns a client of it, as the ambient (same-user) caller.
func (e *env) wire() *client.Client {
	e.t.Helper()
	l, target := testListener(e.t)
	h := httpapi.New(e.svc, httpapi.Options{})
	srv := httpapi.NewServer(h, nil)
	go srv.Serve(l)
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = srv.Shutdown(ctx)
	})
	c, err := client.Dial(e.ctx, target)
	e.must(err, "dialing the socket")
	e.t.Cleanup(func() { c.Close() })
	return c
}

// lookup resolves a session name.
func (e *env) lookup(name string) api.ID {
	e.t.Helper()
	id, err := e.svc.Resolve(e.ctx, name)
	e.must(err, "resolving "+name)
	return id
}

// remote is a principal of a token-only listener with the given tokens.
func (e *env) remote(tokens ...string) wisp.Service {
	return e.as(api.Principal{Kind: api.PrincipalRemote, ID: "remote", Tokens: tokens})
}

// local is a same-user principal of the ambient socket.
func (e *env) local(tokens ...string) wisp.Service {
	return e.as(api.Principal{Kind: api.PrincipalLocal, ID: "local", Tokens: tokens})
}

func (e *env) program() api.Program {
	exe, err := os.Executable()
	e.must(err, "finding the test binary")
	return api.Program{Argv: []string{exe}, Env: []string{programEnv + "=1"}}
}

// pty starts a session that runs the helper program (a scripted session on the fake).
func (e *env) pty(spec api.Spec) wisp.Session {
	e.t.Helper()
	spec.Program = e.program()
	s, err := e.svc.Start(e.ctx, spec)
	e.must(err, "starting a session")
	return s
}

// endReason reads frames until the stream ends and returns the end's reason, or "<open>" when it does not end soon.
func (e *env) endReason(s interface {
	Recv(context.Context) (api.Frame, error)
}) string {
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		f, err := s.Recv(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return "<open>"
			}
			return "error " + code(err)
		}
		if end, ok := f.(api.End); ok {
			return string(end.Reason)
		}
	}
}

// code describes an outcome: "ok", or the error's code with its need or guard.
func code(err error) string {
	if err == nil {
		return "ok"
	}
	e := api.AsError(err)
	s := string(e.Code)
	if e.Need != "" {
		s += " need=" + string(e.Need)
	}
	if e.Guard != "" {
		s += " guard=" + e.Guard
	}
	return s
}

func secret(e *env) string {
	s, err := api.NewToken(nil)
	e.must(err, "making a token")
	return s
}

var roles = []api.Role{api.RoleWatch, api.RoleSuggest, api.RoleOperate, api.RoleOwn}

var scenarios = []struct {
	name string
	run  func(e *env)
}{
	{"roles", scenarioRoles},
	{"tokens", scenarioTokens},
	{"lock", scenarioLock},
	{"pause", scenarioPause},
	{"assistant input", scenarioAssistantInput},
	{"topics", scenarioTopics},
	{"topic caps", scenarioTopicCaps},
	{"topic join order", scenarioTopicJoinOrder},
	{"reduce", scenarioReduce},
	{"boxes", scenarioBoxes},
	{"writer without boxes", scenarioWriterNoBoxes},
	{"writer without boxes over a socket", scenarioWriterNoBoxesWire},
	{"group lock and pause", scenarioGroupPause},
	{"locked stubs", scenarioStubs},
	{"token expiry", scenarioExpiry},
	{"bridge", scenarioBridge},
	{"prompt guard", scenarioPromptGuard},
	{"recording secrets", scenarioRecordingSecrets},
	{"events resync", scenarioEventsResync},
	{"group keep", scenarioGroupKeep},
	{"display policy", scenarioDisplayPolicy},
	{"filter strict", scenarioFilterStrict},
	{"recording paths", scenarioRecordingPaths},
	{"ended names", scenarioEndedNames},
}

// lockAll locks a new session with one token per role and an operate token marked as an assistant's.
func lockAll(e *env) (wisp.Session, map[string]string) {
	secrets := map[string]string{}
	var lock api.LockSpec
	for _, r := range roles {
		secrets[string(r)] = secret(e)
		lock.Tokens = append(lock.Tokens, api.TokenSpec{Label: string(r), Role: r, Secret: secrets[string(r)]})
	}
	secrets["assistant"] = secret(e)
	lock.Tokens = append(lock.Tokens, api.TokenSpec{Label: "assistant", Role: api.RoleOperate,
		Secret: secrets["assistant"], Assistant: true})
	return e.pty(api.Spec{Name: "locked", Lock: &lock}), secrets
}

func scenarioRoles(e *env) {
	s, secrets := lockAll(e)
	principals := []struct {
		name string
		svc  wisp.Service
	}{
		{"remote", e.remote()},
		{"local", e.local()},
		{"remote watch", e.remote(secrets["watch"])},
		{"remote suggest", e.remote(secrets["suggest"])},
		{"remote operate", e.remote(secrets["operate"])},
		{"remote own", e.remote(secrets["own"])},
		{"local own", e.local(secrets["own"])},
	}
	for _, p := range principals {
		h := p.svc.Session(s.ID())
		list, err := p.svc.List(e.ctx, api.Filter{})
		e.note("%s list: %s, %d sessions", p.name, code(err), len(list))
		_, err = p.svc.Resolve(e.ctx, "locked")
		e.note("%s resolve: %s", p.name, code(err))
		info, err := h.Status(e.ctx)
		e.note("%s status: %s, process shown %v", p.name, code(err), info.Process != nil)
		_, err = h.Screen(e.ctx, api.ViewSpec{})
		e.note("%s screen: %s", p.name, code(err))
		_, err = h.Patch(e.ctx, api.SessionPatch{Meta: map[string]*string{"suggest.x": new("1")}})
		e.note("%s meta suggest.x: %s", p.name, code(err))
		_, err = h.Patch(e.ctx, api.SessionPatch{Meta: map[string]*string{"other": new("1")}})
		e.note("%s meta other: %s", p.name, code(err))
		_, err = h.Patch(e.ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "make", By: p.name})})
		e.note("%s suggestion: %s", p.name, code(err))
		_, err = h.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
		e.note("%s input: %s", p.name, code(err))
		_, err = h.Patch(e.ctx, api.SessionPatch{Name: api.Some("locked")}) // keeps the name for the next principal
		e.note("%s rename: %s", p.name, code(err))
		err = h.Remove(e.ctx, api.RemoveOptions{})
		e.note("%s remove without force: %s", p.name, code(err))
	}
}

func scenarioTokens(e *env) {
	s, secrets := lockAll(e)
	own := e.remote(secrets["own"]).Session(s.ID()).(wisp.TokenKeeper)
	operate := e.remote(secrets["operate"]).Session(s.ID()).(wisp.TokenKeeper)
	_, err := operate.Tokens(e.ctx)
	e.note("operate lists tokens: %s", code(err))
	tokens, err := own.Tokens(e.ctx)
	var labels []string
	for _, tk := range tokens {
		labels = append(labels, fmt.Sprintf("%s/%s/%v", tk.Label, tk.Role, tk.Assistant))
	}
	slices.Sort(labels)
	e.note("own lists tokens: %s %v", code(err), labels)
	_, err = own.AddToken(e.ctx, api.TokenSpec{Label: "watch", Role: api.RoleWatch, Secret: secret(e)})
	e.note("add a label in use: %s", code(err))
	extra := secret(e)
	_, err = own.AddToken(e.ctx, api.TokenSpec{Label: "extra", Role: api.RoleWatch, Secret: extra})
	e.note("add a token: %s", code(err))
	_, err = e.remote(extra).Session(s.ID()).Screen(e.ctx, api.ViewSpec{})
	e.note("the added token reads: %s", code(err))

	watcher, err := e.remote(secrets["watch"]).Session(s.ID()).Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching as watch")
	_, err = watcher.Acquire(e.ctx, api.AcquireOptions{})
	e.note("the watch viewer acquires the writer role: %s", code(err))
	e.note("the watch viewer resizes: %s", code(watcher.Send(e.ctx, api.Resize{Cols: 100, Rows: 30})))
	events, err := e.remote(secrets["watch"]).Events(e.ctx, api.EventFilter{})
	e.must(err, "opening events as watch")
	e.note("delete the watch token: %s", code(own.DeleteToken(e.ctx, "watch")))
	e.note("the watch events stream: %s", goneReason(e, events, s.ID()))
	e.note("the watch token's stream ends: %s", e.endReason(watcher))
	_, err = e.remote(secrets["watch"]).Session(s.ID()).Status(e.ctx)
	e.note("the deleted token reads status: %s", code(err))
	e.note("delete a missing token: %s", code(own.DeleteToken(e.ctx, "nobody")))
	_, err = e.remote(extra).Session(s.ID()).(wisp.TokenKeeper).AddToken(e.ctx,
		api.TokenSpec{Label: "more", Role: api.RoleOwn, Secret: secret(e)})
	e.note("watch adds a token: %s", code(err))
	e.note("delete the last own token: %s", code(own.DeleteToken(e.ctx, "own")))
}

// goneReason reads an events stream until the session leaves it and returns why, or what ended the stream.
func goneReason(e *env, s wisp.EventStream, id api.ID) string {
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		f, err := s.Recv(ctx)
		if err != nil {
			return "error " + code(err)
		}
		switch f := f.(type) {
		case api.Gone:
			if f.ID == id {
				return "gone " + string(f.Reason)
			}
		case api.End:
			return "end " + string(f.Reason)
		}
	}
}

func scenarioLock(e *env) {
	s := e.pty(api.Spec{Name: "open"})
	local := e.local().Session(s.ID())
	viewer, err := local.Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching")
	ownSecret := secret(e)
	info, err := local.(wisp.Locker).Lock(e.ctx, api.LockSpec{Tokens: []api.TokenSpec{
		{Label: "own", Role: api.RoleOwn, Secret: ownSecret}}})
	e.note("lock: %s, locked %v", code(err), info.Locked)
	e.note("the open stream ends: %s", e.endReason(viewer))
	_, err = local.Status(e.ctx)
	e.note("local without token reads status: %s", code(err))
	owner := e.local(ownSecret).Session(s.ID()).(wisp.Locker)
	_, err = owner.Lock(e.ctx, api.LockSpec{Tokens: []api.TokenSpec{{Label: "o2", Role: api.RoleOwn, Secret: secret(e)}}})
	e.note("lock again: %s", code(err))
	info, err = owner.Unlock(e.ctx)
	e.note("unlock: %s, locked %v", code(err), info.Locked)
	_, err = owner.Unlock(e.ctx)
	e.note("unlock again: %s", code(err))
	_, err = local.(wisp.TokenKeeper).Tokens(e.ctx)
	e.note("tokens of an open session: %s", code(err))
}

func scenarioPause(e *env) {
	s, secrets := lockAll(e)
	operate := e.remote(secrets["operate"]).Session(s.ID())
	suggest := e.remote(secrets["suggest"]).Session(s.ID())
	watch := e.remote(secrets["watch"]).Session(s.ID())
	_, err := suggest.Patch(e.ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "make test", By: "bot"})})
	e.note("suggest before the pause: %s", code(err))
	watcher, err := watch.Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching as watch")
	_, err = watch.Patch(e.ctx, api.SessionPatch{Paused: api.Some(true)})
	e.note("watch pauses: %s", code(err))
	info, err := operate.Patch(e.ctx, api.SessionPatch{Paused: api.Some(true)})
	e.note("operate pauses: %s, paused %v", code(err), info.Attention != nil && info.Attention.Assistant.Paused)
	e.note("the watch stream ends: %s", e.endReason(watcher))
	_, err = watch.Screen(e.ctx, api.ViewSpec{})
	e.note("watch screen while paused: %s", code(err))
	_, err = watch.Status(e.ctx)
	e.note("watch status while paused: %s", code(err))
	_, err = watch.Attach(e.ctx, api.AttachOptions{})
	e.note("watch attach while paused: %s", code(err))
	_, err = suggest.Patch(e.ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "rm"})})
	e.note("suggest while paused: %s", code(err))
	info, err = operate.Status(e.ctx)
	sg := ""
	if err == nil && info.Attention.Assistant.Suggestion != nil {
		sg = info.Attention.Assistant.Suggestion.Text + " by " + info.Attention.Assistant.Suggestion.By
	}
	e.note("operate sees the suggestion: %s %q", code(err), sg)
	_, err = operate.Screen(e.ctx, api.ViewSpec{})
	e.note("operate screen while paused: %s", code(err))
	_, err = operate.Patch(e.ctx, api.SessionPatch{Paused: api.Some(false)})
	e.note("operate resumes: %s", code(err))
	_, err = watch.Screen(e.ctx, api.ViewSpec{})
	e.note("watch screen after the pause: %s", code(err))
	info, err = operate.Patch(e.ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{})})
	e.note("clear the suggestion: %s, left %v", code(err), err == nil && info.Attention.Assistant.Suggestion != nil)
}

func scenarioAssistantInput(e *env) {
	s, secrets := lockAll(e)
	asst := e.remote(secrets["assistant"]).Session(s.ID())
	operate := e.remote(secrets["operate"]).Session(s.ID())
	_, err := asst.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	e.note("assistant token types: %s", code(err))
	_, err = asst.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter})
	e.note("assistant token attaches as writer: %s", code(err))
	w, err := operate.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter})
	e.must(err, "attaching as writer")
	_, err = asst.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	e.note("assistant token types under a writer: %s", code(err))
	_, err = operate.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}, Assistant: true})
	e.note("marked input under a writer: %s", code(err))
	_, err = operate.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	e.note("person input under a writer: %s", code(err))
	e.must(w.Close(e.ctx), "closing the writer")
	_, err = operate.Patch(e.ctx, api.SessionPatch{Paused: api.Some(true)})
	e.must(err, "pausing")
	_, err = asst.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	e.note("assistant token types while paused: %s", code(err))
	_, err = operate.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}, Assistant: true})
	e.note("marked input while paused: %s", code(err))
}

func topicStream(e *env, group string, o api.TopicOptions) wisp.TopicStream {
	e.t.Helper()
	ts, err := e.svc.Topics(e.ctx, group, o)
	e.must(err, "opening topics")
	return ts
}

func push(topic, data string) api.Push { return api.Push{Topic: topic, Data: jsontext.Value(data)} }

// send sends a frame on a topics stream and returns its outcome: the server answers a frame it refuses with an
// error frame, which a ping after it brings back in order.
func (e *env) send(ts wisp.TopicStream, f api.Frame) string {
	e.t.Helper()
	if err := ts.Send(e.ctx, f); err != nil {
		return "send " + code(err)
	}
	e.pings++
	if err := ts.Send(e.ctx, api.Ping{ID: e.pings}); err != nil {
		return "ping " + code(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	out := "ok"
	for {
		fr, err := ts.Recv(ctx)
		if err != nil {
			return "recv " + code(err)
		}
		switch fr := fr.(type) {
		case api.ErrorFrame:
			out = code(fr.Error)
		case api.Pong:
			if fr.ID == e.pings {
				return out
			}
		case api.End:
			return "end " + string(fr.Reason)
		}
	}
}

func scenarioTopics(e *env) {
	_, err := e.svc.PutGroup(e.ctx, "g", api.GroupSpec{Extensions: []api.Extension{{Name: "ext", Source: "return {}"}}})
	e.must(err, "declaring the group")
	ctl := topicStream(e, "g", api.TopicOptions{Role: api.TopicController})
	disp := topicStream(e, "g", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true})
	obs := topicStream(e, "g", api.TopicOptions{})
	other := topicStream(e, "g", api.TopicOptions{Role: api.TopicDisplay})
	steps := []struct {
		who string
		s   wisp.TopicStream
		f   api.Frame
	}{
		{"controller push", ctl, push("a", `1`)},
		{"controller push declared state", ctl, push(api.StateTopicPrefix+"ext", `1`)},
		{"controller push undeclared state", ctl, push(api.StateTopicPrefix+"nope", `1`)},
		{"keyboard push declared state", disp, push(api.StateTopicPrefix+"ext", `2`)},
		{"keyboard push other topic", disp, push("b", `1`)},
		{"display push declared state", other, push(api.StateTopicPrefix+"ext", `3`)},
		{"observer push", obs, push("c", `1`)},
		{"observer emit", obs, api.Emit{Topic: "e", Data: jsontext.Value(`1`)}},
		{"display emit", other, api.Emit{Topic: "e", Data: jsontext.Value(`1`)}},
		{"keyboard emit", disp, api.Emit{Topic: "e", Data: jsontext.Value(`1`)}},
		{"observer call", obs, api.Call{Topic: "q", ID: 1}},
		{"controller clears a", ctl, push("a", `null`)},
	}
	for _, st := range steps {
		e.note("%s: %s", st.who, e.send(st.s, st.f))
	}
	g, err := e.svc.Group(e.ctx, "g")
	e.note("retained topics: %s %v", code(err), g.Topics)
	_, err = e.svc.PutGroup(e.ctx, "g", api.GroupSpec{})
	e.must(err, "dropping the extension")
	g, err = e.svc.Group(e.ctx, "g")
	e.note("retained topics without the extension: %s %v", code(err), g.Topics)
}

// scenarioTopicJoinOrder checks that a display joining with the keyboard learns it has it before the retained
// pushes, so its push handlers may emit at once.
func scenarioTopicJoinOrder(e *env) {
	_, err := e.svc.PutGroup(e.ctx, "g", api.GroupSpec{})
	e.must(err, "declaring the group")
	ctl := topicStream(e, "g", api.TopicOptions{Role: api.TopicController})
	e.note("controller push: %s", e.send(ctl, push("a", `1`)))
	disp := topicStream(e, "g", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true})
	me := disp.Ready().Client
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	var seen []string
	for len(seen) == 0 || !strings.HasPrefix(seen[len(seen)-1], "push") {
		f, err := disp.Recv(ctx)
		if err != nil {
			seen = append(seen, "error "+code(err))
			break
		}
		switch f := f.(type) {
		case api.GroupState:
			seen = append(seen, fmt.Sprintf("group keyboard mine %v", f.Keyboard == me))
		case api.Push:
			seen = append(seen, "push "+f.Topic)
		}
	}
	if len(seen) == 0 || seen[0] != "group keyboard mine true" {
		e.t.Errorf("the display did not learn it has the keyboard before the retained pushes: %v", seen)
	}
	e.note("display joins: %s", strings.Join(seen, ", "))
}

func scenarioTopicCaps(e *env) {
	_, err := e.svc.PutGroup(e.ctx, "g", api.GroupSpec{})
	e.must(err, "declaring the group")
	ctl := topicStream(e, "g", api.TopicOptions{Role: api.TopicController})
	first := -1
	for i := 0; i < 300 && first < 0; i++ {
		if r := e.send(ctl, push(fmt.Sprintf("t%d", i), `1`)); r != "ok" {
			first = i
			e.note("topic %d: %s", i, r)
		}
	}
	e.note("first refused topic: %d", first)
	for i := 0; i < 300; i++ {
		e.must(ctl.Send(e.ctx, push(fmt.Sprintf("t%d", i), `null`)), "clearing topics")
	}
	big := `"` + strings.Repeat("x", 200<<10) + `"`
	first = -1
	for i := 0; i < 40 && first < 0; i++ {
		if r := e.send(ctl, push(fmt.Sprintf("big%d", i), big)); r != "ok" {
			first = i
			e.note("big push %d: %s", i, r)
		}
	}
	e.note("first refused big push: %d", first)
	e.note("replace a retained topic: %s", e.send(ctl, push("big0", `1`)))
	g, err := e.svc.Group(e.ctx, "g")
	e.note("retained after the caps: %s %d", code(err), len(g.Topics))
}

func scenarioReduce(e *env) {
	_, err := e.svc.PutGroup(e.ctx, "r", api.GroupSpec{Policy: api.GroupPolicy{Type: "free", Read: "screen"}})
	e.must(err, "declaring the group")
	disp := topicStream(e, "r", api.TopicOptions{Role: api.TopicDisplay})
	red := e.svc.(wisp.PolicyReducer)
	g, err := red.ReduceGroup(e.ctx, "r", api.GroupPolicy{Type: "keys"})
	e.note("reduce type to keys: %s, policy %+v", code(err), g.Policy)
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	seen := "none"
	for seen == "none" {
		f, err := disp.Recv(ctx)
		if err != nil {
			seen = "error " + code(err)
			break
		}
		if st, ok := f.(api.GroupState); ok && st.Policy != nil && st.Policy.Type == "keys" {
			seen = fmt.Sprintf("%+v", *st.Policy)
		}
	}
	e.note("displays see the policy: %s", seen)
	_, err = red.ReduceGroup(e.ctx, "r", api.GroupPolicy{Type: "free"})
	e.note("raise type to free: %s", code(err))
	_, err = red.ReduceGroup(e.ctx, "nope", api.GroupPolicy{Type: "keys"})
	e.note("reduce a missing group: %s", code(err))
	_, err = e.local().(wisp.PolicyReducer).ReduceGroup(e.ctx, "r", api.GroupPolicy{Read: "none"})
	e.note("local reduces read: %s", code(err))
	_, err = e.remote().(wisp.PolicyReducer).ReduceGroup(e.ctx, "r", api.GroupPolicy{Read: "none"})
	e.note("remote without token reduces: %s", code(err))
}

func scenarioBoxes(e *env) {
	under := e.pty(api.Spec{Name: "under"})
	box := e.pty(api.Spec{Name: "box", Over: &api.OverSpec{Session: "under", Title: "Box"}})
	bi, err := box.Status(e.ctx)
	e.must(err, "reading the box")
	if bi.Over == nil || bi.Over.Under == nil {
		e.t.Fatalf("the box reports no session underneath: %+v", bi.Over)
	}
	e.note("box over: under=%v title=%q grab=%s backdrop=%s shown=%v", bi.Over.Under.Session == under.ID(),
		bi.Over.Under.Title, bi.Over.Under.Grab, bi.Over.Under.Backdrop, bi.Over.Under.Shown)
	v, err := box.Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching to the box")
	bi, err = box.Status(e.ctx)
	e.must(err, "reading the box")
	if bi.Over == nil || bi.Over.Under == nil {
		e.t.Fatalf("the box reports no session underneath: %+v", bi.Over)
	}
	e.note("box after a viewer attached: shown=%v held=%v", bi.Over.Under.Shown, bi.Over.Under.Held)
	e.must(v.Close(e.ctx), "closing the viewer")
	_, err = e.svc.Start(e.ctx, api.Spec{Name: "nested", Program: e.program(), Over: &api.OverSpec{Session: "box"}})
	e.note("a box over a box: %s", code(err))
	ui, err := under.Status(e.ctx)
	e.must(err, "reading the underlying session")
	e.note("underlying boxes: %v", ui.Over != nil && slices.Equal(ui.Over.Boxes, []api.ID{box.ID()}))
	_, err = under.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}, Require: api.Require{NoBoxes: true}})
	e.note("input with no_boxes under a box: %s", code(err))
	_, err = under.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	e.note("input without the guard: %s", code(err))
	e.must(under.Stop(e.ctx, api.StopOptions{Kill: true}), "stopping the underlying session")
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		bi, err = box.Status(ctx)
		if err != nil || bi.Process.State == api.StateEnded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Not compared: whether the ended box keeps its over section (see the note in boxes.go).
	state, by := "", ""
	if err == nil {
		state = string(bi.Process.State)
		if bi.Process.Exit != nil {
			by = string(bi.Process.Exit.EndedBy)
		}
	}
	e.note("the box after its underlying session ended: %s %s %s", code(err), state, by)
	_, err = e.svc.Start(e.ctx, api.Spec{Name: "nobox", Transport: api.TransportBridge,
		Over: &api.OverSpec{Session: "missing"}})
	e.note("a box over a missing session: %s", code(err))
}

// scenarioWriterNoBoxes checks RequireNoBoxes on a write attach and on acquire: a box that opens while the role is
// held does not take it back, and while a box is over the session the role is refused with guard no_boxes.
func scenarioWriterNoBoxes(e *env) { writerNoBoxes(e, e.svc, "nb") }

// scenarioWriterNoBoxesWire is scenarioWriterNoBoxes through a real client over a real socket, where the client
// builds the frames from the options; once a box's Stop or Remove returned, the role is free again.
func scenarioWriterNoBoxesWire(e *env) {
	c := e.wire()
	writerNoBoxes(e, c, "nbw")
	for _, end := range []string{"stop", "remove"} {
		box := e.pty(api.Spec{Name: "nbw-" + end, Over: &api.OverSpec{Session: "nbw"}})
		var err error
		if end == "stop" {
			err = c.Session(box.ID()).Stop(e.ctx, api.StopOptions{Kill: true})
		} else {
			err = c.Session(box.ID()).Remove(e.ctx, api.RemoveOptions{Force: true})
		}
		e.must(err, "ending the box")
		w, err := c.Session(e.lookup("nbw")).Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter, RequireNoBoxes: true})
		e.note("write attach right after the box's %s: %s", end, guardOf(err))
		if err == nil {
			_, err = w.Acquire(e.ctx, api.AcquireOptions{RequireNoBoxes: true})
			e.note("acquire right after the box's %s: %s", end, guardOf(err))
			e.must(w.Close(e.ctx), "closing the writer")
		}
	}
}

func guardOf(err error) string {
	if ae := api.AsError(err); ae != nil {
		return string(ae.Code) + "/" + ae.Guard
	}
	return "ok"
}

func writerNoBoxes(e *env, svc wisp.Service, name string) {
	under := svc.Session(e.pty(api.Spec{Name: name}).ID())
	w, err := under.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter, RequireNoBoxes: true})
	e.note("write attach without boxes: %s", guardOf(err))
	e.must(err, "attaching as writer")
	defer w.Close(e.ctx)
	box := e.pty(api.Spec{Name: name + "-box", Over: &api.OverSpec{Session: name}})
	ui, err := under.Status(e.ctx)
	e.must(err, "reading the session")
	e.note("writer kept after a box opened: %v", ui.Clients != nil && ui.Clients.Writer != nil &&
		ui.Clients.Writer.ID == w.Ready().Client)
	e.must(w.Release(e.ctx), "releasing the role")
	// The fake and the server could agree on letting the role through (a client that drops the guard), so the
	// refusals are required, not only compared.
	_, err = w.Acquire(e.ctx, api.AcquireOptions{RequireNoBoxes: true})
	e.note("acquire under a box: %s", guardOf(err))
	if guardOf(err) != "guard/no_boxes" {
		e.t.Errorf("acquire under a box: %v", err)
	}
	_, err = under.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter, RequireNoBoxes: true})
	e.note("write attach under a box: %s", guardOf(err))
	if guardOf(err) != "guard/no_boxes" {
		e.t.Errorf("write attach under a box: %v", err)
	}
	_, err = under.Attach(e.ctx, api.AttachOptions{RequireNoBoxes: true})
	e.note("require_no_boxes on a viewer: %s", guardOf(err))
	_, err = w.Acquire(e.ctx, api.AcquireOptions{})
	e.note("acquire without the guard: %s", guardOf(err))
	e.must(w.Release(e.ctx), "releasing the role")
	e.must(box.Remove(e.ctx, api.RemoveOptions{Force: true}), "removing the box")
}

// scenarioGroupPause checks a locked group: its members use the group's tokens, and pausing one member's assistants
// takes the group's topics from them too.
func scenarioGroupPause(e *env) {
	secrets := map[string]string{}
	var lock api.LockSpec
	for _, r := range roles {
		secrets[string(r)] = secret(e)
		lock.Tokens = append(lock.Tokens, api.TokenSpec{Label: string(r), Role: r, Secret: secrets[string(r)]})
	}
	spec := api.GroupSpec{Lock: &lock, Members: []api.MemberSpec{{Member: "sh", Program: e.program()}}}
	_, err := e.svc.PutGroup(e.ctx, "team", spec)
	e.must(err, "declaring the locked group")
	id, err := e.svc.Resolve(e.ctx, "team/sh")
	e.must(err, "finding the member")
	m := e.svc.Session(id)
	_, err = e.local().Session(m.ID()).Screen(e.ctx, api.ViewSpec{})
	e.note("local without token reads a member: %s", code(err))
	_, err = e.remote(secrets["watch"]).Session(m.ID()).Screen(e.ctx, api.ViewSpec{})
	e.note("the group's watch token reads a member: %s", code(err))
	_, err = e.svc.PutGroup(e.ctx, "team", spec)
	e.note("declaring the locked group again as the system: %s", code(err))
	_, err = e.local(secrets["watch"]).PutGroup(e.ctx, "team", spec)
	e.note("declaring it again with the watch token: %s", code(err))
	_, err = e.svc.PutGroup(e.ctx, "open", api.GroupSpec{})
	e.must(err, "declaring an open group")
	_, err = e.svc.PutGroup(e.ctx, "open", api.GroupSpec{Lock: &lock})
	e.note("locking an existing open group: %s", code(err))
	member := api.Spec{Group: "team", Member: "x", Program: e.program(), Lock: &lock}
	_, err = e.svc.Start(e.ctx, member)
	e.note("a member with its own lock: %s", code(err))

	watch, suggest := e.remote(secrets["watch"]), e.remote(secrets["suggest"])
	_, err = watch.Topics(e.ctx, "team", api.TopicOptions{})
	e.note("watch opens topics: %s", code(err))
	obs, err := suggest.Topics(e.ctx, "team", api.TopicOptions{})
	e.must(err, "opening topics as suggest")
	kb, err := suggest.Topics(e.ctx, "team", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true})
	e.must(err, "opening topics as suggest")
	g, err := e.svc.Group(e.ctx, "team")
	e.note("a suggest display gets no keyboard: %s %v", code(err), g.State.Keyboard == "")
	_, err = e.remote(secrets["operate"]).Session(m.ID()).Patch(e.ctx, api.SessionPatch{Paused: api.Some(true)})
	e.note("operate pauses the member: %s", code(err))
	e.note("the suggest observer ends: %s", e.endReason(obs))
	e.note("the suggest display ends: %s", e.endReason(kb))
	_, err = watch.Group(e.ctx, "team")
	e.note("watch reads the group while paused: %s", code(err))
	_, err = suggest.Topics(e.ctx, "team", api.TopicOptions{})
	e.note("suggest opens topics while paused: %s", code(err))
	_, err = e.remote(secrets["operate"]).Group(e.ctx, "team")
	e.note("operate reads the group while paused: %s", code(err))
}

// scenarioStubs checks what principals without the token learn of a locked session: an ambient one sees its stub in
// lists and events streams, and nobody may replace it.
func scenarioStubs(e *env) {
	s, secrets := lockAll(e)
	events, err := e.local().Events(e.ctx, api.EventFilter{})
	e.must(err, "opening events as local")
	e.note("local events: %s", firstUpsert(e, events, s.ID()))
	_, err = e.local().Start(e.ctx, api.Spec{Name: "locked", Program: e.program(), IfExists: api.IfExistsReplace})
	e.note("local replaces the locked session: %s", code(err))
	_, err = s.Status(e.ctx)
	e.note("the locked session afterwards: %s", code(err))
	_, err = e.local(secrets["operate"]).Start(e.ctx, api.Spec{Name: "locked", Program: e.program(),
		IfExists: api.IfExistsReplace})
	e.note("local with operate replaces it: %s", code(err))
	open := e.pty(api.Spec{Name: "open"})
	watched, err := e.local().Events(e.ctx, api.EventFilter{Sessions: []api.ID{open.ID()}})
	e.must(err, "opening events on the open session")
	e.note("events before the lock: %s", firstUpsert(e, watched, open.ID()))
	_, err = open.(wisp.Locker).Lock(e.ctx, api.LockSpec{Tokens: []api.TokenSpec{
		{Label: "own", Role: api.RoleOwn, Secret: secret(e)}}})
	e.must(err, "locking the open session")
	e.note("events after the lock: %s", firstUpsert(e, watched, open.ID()))
}

// firstUpsert reads an events stream until the session's next upsert or gone and describes it.
func firstUpsert(e *env, s wisp.EventStream, id api.ID) string {
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		f, err := s.Recv(ctx)
		if err != nil {
			return "error " + code(err)
		}
		switch f := f.(type) {
		case api.Upsert:
			if f.ID == id {
				return fmt.Sprintf("upsert locked=%v process=%v sections=%d", f.Session.Locked, f.Session.Process != nil,
					len(f.Sections))
			}
		case api.Gone:
			if f.ID == id {
				return "gone " + string(f.Reason)
			}
		}
	}
}

// scenarioExpiry checks that a token's TTL ends what it opened and removes it from the lock.
func scenarioExpiry(e *env) {
	s, secrets := lockAll(e)
	own := e.remote(secrets["own"]).Session(s.ID()).(wisp.TokenKeeper)
	brief := secret(e)
	_, err := own.AddToken(e.ctx, api.TokenSpec{Label: "brief", Role: api.RoleWatch, Secret: brief,
		TTL: api.Duration(300 * time.Millisecond)})
	e.must(err, "adding a token with a TTL")
	v, err := e.remote(brief).Session(s.ID()).Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching with it")
	e.note("the stream of the expired token: %s", e.endReason(v))
	_, err = e.remote(brief).Session(s.ID()).Status(e.ctx)
	e.note("the expired token reads status: %s", code(err))
	tokens, err := own.Tokens(e.ctx)
	left := slices.ContainsFunc(tokens, func(t api.TokenInfo) bool { return t.Label == "brief" })
	e.note("the expired token is still listed: %s %v", code(err), left)
}

// bridge starts a bridge session and connects its feed.
func (e *env) bridge(name string) (wisp.Session, wisp.Feed) {
	e.t.Helper()
	s, err := e.svc.Start(e.ctx, api.Spec{Name: name, Transport: api.TransportBridge})
	e.must(err, "starting a bridge")
	f, err := s.Feed(e.ctx, api.FeedOptions{})
	e.must(err, "connecting the feed")
	return s, f
}

// feedSend sends frames on a feed; a feed answers a frame it refuses with an error frame, which this does not read.
func (e *env) feedSend(f wisp.Feed, frames ...api.Frame) {
	e.t.Helper()
	for _, fr := range frames {
		e.must(f.Send(e.ctx, fr), "sending on the feed")
	}
}

func out(s string) api.Output { return api.Output{Data: []byte(s)} }

// feedNext reads a feed until a frame of type T comes and describes it, or says what came instead.
func feedNext[T api.Frame](e *env, f wisp.Feed) string {
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		fr, err := f.Recv(ctx)
		if err != nil {
			return "error " + code(err)
		}
		switch fr := fr.(type) {
		case T:
			switch v := any(fr).(type) {
			case api.Input:
				return fmt.Sprintf("input %q", v.Data)
			case api.ErrorFrame:
				return "error frame " + code(v.Error)
			}
			return fr.FrameType()
		case api.End:
			return "end " + string(fr.Reason)
		}
	}
}

// describe reads an attach stream until the mark with label, or its end, and describes what came besides the
// first picture: output joined between the other frames, modes, typed input and lines, marks, the exit, and the end.
func describe(e *env, a wisp.Attachment, label string) []string {
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	var seen []string
	var text []byte
	flush := func() {
		if len(text) > 0 {
			seen = append(seen, fmt.Sprintf("output %q", text))
			text = nil
		}
	}
	for {
		fr, err := a.Recv(ctx)
		if err != nil {
			flush()
			return append(seen, "error "+code(err))
		}
		switch f := fr.(type) {
		case api.Output:
			text = append(text, f.Data...)
			continue
		case api.Reset, api.Redraw:
			continue
		}
		flush()
		switch f := fr.(type) {
		case api.Mode:
			s := fmt.Sprintf("mode alt=%v paste=%v hidden=", f.AltScreen, f.Modes.BracketedPaste)
			if f.HiddenInput != nil {
				s += fmt.Sprint(*f.HiddenInput)
			}
			if f.TTY != nil {
				s += fmt.Sprintf(" tty=%+v", *f.TTY)
			}
			seen = append(seen, s)
		case api.Input:
			seen = append(seen, fmt.Sprintf("input %q", f.Data))
		case api.TypedLine:
			seen = append(seen, fmt.Sprintf("typed %s prompt=%q data=%q dropped=%v sealed=%v", f.Mark, f.Prompt, f.Data,
				f.Dropped, f.Sealed != nil))
		case api.Marked:
			seen = append(seen, fmt.Sprintf("mark %s by %s", f.Label, f.Source))
			if f.Label == label {
				return seen
			}
		case api.Exited:
			seen = append(seen, fmt.Sprintf("exited %d", *f.Exit.Code))
		case api.End:
			return append(seen, "end "+string(f.Reason))
		default:
			seen = append(seen, fr.FrameType())
		}
	}
}

// scenarioBridge checks a bridge's feed: its states, marks, modes, input, refused frames, and exit.
func scenarioBridge(e *env) {
	s, err := e.svc.Start(e.ctx, api.Spec{Name: "br", Transport: api.TransportBridge})
	e.must(err, "starting a bridge")
	info, err := s.Status(e.ctx)
	e.note("before the feed: %s %s", code(err), info.Process.State)
	feed, err := s.Feed(e.ctx, api.FeedOptions{})
	e.must(err, "connecting the feed")
	_, err = s.Feed(e.ctx, api.FeedOptions{})
	e.note("a second feed: %s", code(err))
	info, err = s.Status(e.ctx)
	e.note("with the feed: %s %s feeds=%d", code(err), info.Process.State, info.Clients.Feeds)
	v, err := s.Attach(e.ctx, api.AttachOptions{})
	e.must(err, "attaching")
	e.feedSend(feed, out("hello\r\n\x1b[?2004h"), api.Mark{Label: "m1"},
		api.FeedState{TTY: &api.TTY{Canonical: true, Echo: true}})
	e.feedSend(feed, api.Resize{Cols: 10, Rows: 10})
	e.note("a resize from the feed: %s", feedNext[api.ErrorFrame](e, feed))
	_, err = s.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "ls\r"}}})
	e.note("input: %s, the feed gets %s", code(err), feedNext[api.Input](e, feed))
	_, err = s.Input(e.ctx, api.Batch{Steps: []api.Step{{Paste: "a\nb"}}})
	e.note("a paste: %s, the feed gets %s", code(err), feedNext[api.Input](e, feed))
	info, err = s.Status(e.ctx)
	e.note("terminal: %s paste=%v hidden=%v tty=%+v", code(err), info.Terminal.Modes.BracketedPaste,
		info.Terminal.HiddenInput != nil && *info.Terminal.HiddenInput, info.Process.TTY)
	e.feedSend(feed, api.Exited{Exit: api.Exit{Code: new(3)}})
	for _, line := range describe(e, v, "") {
		e.note("viewer: %s", line)
	}
	info, err = s.Status(e.ctx)
	e.note("after the exit: %s %s by %s", code(err), info.Process.State, info.Process.Exit.EndedBy)
}

// scenarioPromptGuard checks Require.Prompt on a bridge whose output carries the shell's marks.
func scenarioPromptGuard(e *env) {
	s, feed := e.bridge("sh")
	try := func(what string, seq uint64, text string) {
		_, err := s.Input(e.ctx, api.Batch{Steps: []api.Step{{Paste: text}}, Require: api.Require{Prompt: seq}})
		e.note("%s: %s", what, code(err))
	}
	try("before any prompt", 1, "ls")
	e.feedSend(feed, out("\x1b]133;A\x07$ \x1b]133;B\x07"))
	info, err := s.Status(e.ctx)
	e.note("at the first prompt: %s %s %d", code(err), info.Shell.State, info.Shell.PromptSeq)
	try("bracketed paste off", 1, "ls")
	e.feedSend(feed, out("\x1b[?2004h"))
	try("another prompt_seq", 2, "ls")
	e.feedSend(feed, out("\x1b[?1049h"))
	try("on the alternate screen", 1, "ls")
	e.feedSend(feed, out("\x1b[?1049l"), api.FeedState{TTY: &api.TTY{Canonical: true, Echo: false}})
	try("reading hidden input", 1, "ls")
	e.feedSend(feed, api.FeedState{TTY: &api.TTY{Canonical: true, Echo: true}})
	try("at the prompt", 1, "ls")
	e.note("the feed gets %s", feedNext[api.Input](e, feed))
	try("again after typing", 1, "pwd")
	e.feedSend(feed, out("\x1b]133;C\x07file\r\n\x1b]133;D;0\x07\x1b]133;A\x07$ \x1b]133;B\x07"))
	info, err = s.Status(e.ctx)
	e.note("at the next prompt: %s %s %d", code(err), info.Shell.State, info.Shell.PromptSeq)
	try("the next prompt", 2, "pwd")
	_, err = s.Input(e.ctx, api.Batch{Steps: []api.Step{{Text: "ls"}}, Require: api.Require{Prompt: 2}})
	e.note("a text step: %s", code(err))
	w, err := s.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter})
	e.must(err, "attaching as the writer")
	e.feedSend(feed, out("\r\n\x1b]133;A\x07$ \x1b]133;B\x07"))
	info, err = s.Status(e.ctx)
	e.must(err, "reading the session")
	typed := info.Activity.InputSeq
	e.must(w.Send(e.ctx, api.Input{Data: []byte("x")}), "typing as the writer")
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for info.Activity.InputSeq == typed && ctx.Err() == nil {
		time.Sleep(5 * time.Millisecond)
		info, err = s.Status(e.ctx)
		e.must(err, "reading the session")
	}
	e.note("the writer typed: input_seq +%d", info.Activity.InputSeq-typed)
	try("after the writer typed", 3, "pwd")
}

// scenarioRecordingSecrets checks what live recording streams (AttachOptions.Input) get of typed lines in each
// secrets mode: echoed lines as typed, a line typed while input is hidden as a secret, a secret step never, and a
// line the program printed nothing for as unechoed.
func scenarioRecordingSecrets(e *env) {
	s, feed := e.bridge("login")
	typed := []string{api.TypeTyped}
	streams := []struct {
		name string
		o    api.AttachOptions
	}{
		{"mark", api.AttachOptions{Input: true, Frames: typed, Secrets: api.SecretsMark}},
		{"drop", api.AttachOptions{Input: true, Frames: typed, Secrets: api.SecretsDrop}},
		{"no typed frames", api.AttachOptions{Input: true}},
		{"passwords", api.AttachOptions{Input: true, Passwords: true}},
	}
	var as []wisp.Attachment
	for _, st := range streams {
		a, err := s.Attach(e.ctx, st.o)
		e.must(err, "attaching "+st.name)
		as = append(as, a)
	}
	_, err := s.Attach(e.ctx, api.AttachOptions{Input: true, Secrets: api.SecretsSeal})
	e.note("sealing without a key: %s", code(err))
	_, err = s.Attach(e.ctx, api.AttachOptions{Input: true, SecretPrompt: "("})
	e.note("a broken secret prompt: %s", code(err))
	input := func(st api.Step) {
		_, err := s.Input(e.ctx, api.Batch{Steps: []api.Step{st}})
		e.must(err, "typing")
	}
	e.feedSend(feed, out("$ "))
	input(api.Step{Text: "ls\r"})
	e.feedSend(feed, out("ls\r\nfile\r\n"), api.FeedState{TTY: &api.TTY{Canonical: true, Echo: false}},
		out("Password: "))
	input(api.Step{Text: "hunter2\r"})
	e.feedSend(feed, out("\r\n"), api.FeedState{TTY: &api.TTY{Canonical: true, Echo: true}}, out("$ "))
	input(api.Step{Text: "tok", Secret: true})
	input(api.Step{Text: "xyz\r"})
	e.feedSend(feed, out("\r\n$ "))
	e.must(as[0].Send(e.ctx, api.Mark{Label: "end"}), "marking")
	for i, a := range as {
		for _, line := range describe(e, a, "end") {
			e.note("%s: %s", streams[i].name, line)
		}
	}
}

// scenarioEventsResync checks how an events stream resumes: from the latest cursor without a snapshot, and from a
// cursor the server does not know with a resync and a fresh one.
func scenarioEventsResync(e *env) {
	e.bridge("quiet")
	first, err := e.svc.Events(e.ctx, api.EventFilter{})
	e.must(err, "opening events")
	frames := func(s wisp.EventStream) (string, string) {
		ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
		defer cancel()
		var kinds []string
		for {
			f, err := s.Recv(ctx)
			if err != nil {
				return strings.Join(append(kinds, "error "+code(err)), " "), ""
			}
			kinds = append(kinds, f.FrameType())
			if sy, ok := f.(api.Synced); ok {
				return strings.Join(kinds, " "), sy.Cursor
			}
		}
	}
	got, cursor := frames(first)
	e.note("a new stream: %s", got)
	again, err := e.svc.Events(e.ctx, api.EventFilter{Since: cursor})
	e.must(err, "resuming events")
	got, resumed := frames(again)
	e.note("from the latest cursor: %s, same cursor %v", got, resumed == cursor)
	foreign, err := e.svc.Events(e.ctx, api.EventFilter{Since: "elsewhere.7"})
	e.must(err, "resuming events")
	got, _ = frames(foreign)
	e.note("from an unknown cursor: %s", got)
}

// members describes a group's sessions: member and state, in member order.
func (e *env) members(group string) string {
	e.t.Helper()
	list, err := e.svc.List(e.ctx, api.Filter{Group: group})
	e.must(err, "listing the group")
	var out []string
	for _, in := range list {
		out = append(out, in.Member+"="+string(in.Process.State))
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// scenarioGroupKeep checks a create-only PUT (GroupSpec.IfExists keep): it leaves a declared group as it is, and
// declares an undeclared one without stopping, removing, or restarting a session.
func scenarioGroupKeep(e *env) {
	prog := e.program()
	_, err := e.svc.PutGroup(e.ctx, "k", api.GroupSpec{Members: []api.MemberSpec{
		{Member: "a", Program: prog}, {Member: "b", Program: prog, Later: true}}})
	e.must(err, "declaring the group")
	_, err = e.svc.Start(e.ctx, api.Spec{Group: "k", Member: "x", Program: prog})
	e.must(err, "starting an unlisted member")
	g, err := e.svc.PutGroup(e.ctx, "k", api.GroupSpec{IfExists: api.IfExistsKeep,
		Members: []api.MemberSpec{{Member: "c", Program: prog}}, Policy: api.GroupPolicy{Type: "none"}})
	e.note("keep on a declared group: %s, %d members listed, type %q", code(err), len(g.Members), g.Policy.Type)
	e.note("its sessions: %s", e.members("k"))

	s1, err := e.svc.Start(e.ctx, api.Spec{Group: "u", Member: "s1", Program: prog})
	e.must(err, "starting a member of an undeclared group")
	_, err = e.svc.Start(e.ctx, api.Spec{Group: "u", Member: "s3", Program: prog})
	e.must(err, "starting another member")
	e.must(s1.Stop(e.ctx, api.StopOptions{Kill: true}), "stopping a member")
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	for {
		in, err := s1.Status(ctx)
		if err != nil || in.Process.State == api.StateEnded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	g, err = e.svc.PutGroup(e.ctx, "u", api.GroupSpec{IfExists: api.IfExistsKeep, Members: []api.MemberSpec{
		{Member: "s1", Program: prog}, {Member: "s2", Program: prog}}})
	var listed []string
	for _, m := range g.Members {
		listed = append(listed, m.Member)
	}
	e.note("keep on an undeclared group: %s, listed %v", code(err), listed)
	e.note("its sessions: %s", e.members("u"))
	_, err = e.svc.PutGroup(e.ctx, "u", api.GroupSpec{IfExists: "maybe"})
	e.note("an unknown if_exists: %s", code(err))
}

// scenarioEndedNames checks that names stay unique: a session that takes the name of an ended one, by a start or a
// rename, leaves that one unnamed with its number, also for a group member; a running session keeps its name.
func scenarioEndedNames(e *env) {
	start := func(spec api.Spec) wisp.Session {
		spec.Transport = api.TransportBridge
		s, err := e.svc.Start(e.ctx, spec)
		e.must(err, "starting a bridge")
		return s
	}
	stop := func(s wisp.Session) { e.must(s.Stop(e.ctx, api.StopOptions{}), "stopping a bridge") }
	show := func(s wisp.Session) string {
		in, err := s.Status(e.ctx)
		e.must(err, "reading a status")
		return fmt.Sprintf("%q number %d %s", in.Name, in.Number, in.Process.State)
	}
	old := start(api.Spec{Name: "x"})
	stop(old)
	cur := start(api.Spec{Name: "x"})
	e.note("a start beside an ended x: the old %s, the new %s", show(old), show(cur))
	id, err := e.svc.Resolve(e.ctx, "x")
	e.note("x names the new one: %s %v", code(err), id == cur.ID())
	_, err = e.svc.Start(e.ctx, api.Spec{Name: "x", Transport: api.TransportBridge})
	e.note("a start beside a running x: %s", code(err))
	list, err := e.svc.List(e.ctx, api.Filter{Match: "x"})
	e.note("sessions named x: %s %d", code(err), len(list))
	stop(cur)
	y := start(api.Spec{Name: "y"})
	_, err = y.Patch(e.ctx, api.SessionPatch{Name: api.Some("x")})
	e.note("a rename to x beside an ended x: %s, the ended one %s", code(err), show(cur))
	m := start(api.Spec{Group: "g", Member: "m"})
	stop(m)
	m2 := start(api.Spec{Group: "g", Member: "m"})
	e.note("a member beside its ended self: the old %s, the new %s", show(m), show(m2))
	e.note("the group's sessions: %s", e.members("g"))
}

// scenarioDisplayPolicy checks that input a group display marks as its own (Batch.Display, AttachOptions.Display)
// follows the group's GroupPolicy.Type, and unmarked input does not.
func scenarioDisplayPolicy(e *env) {
	s, err := e.svc.Start(e.ctx, api.Spec{Group: "d", Member: "m", Transport: api.TransportBridge})
	e.must(err, "starting the bridge")
	feed, err := s.Feed(e.ctx, api.FeedOptions{})
	e.must(err, "connecting the feed")
	_, err = e.svc.PutGroup(e.ctx, "d", api.GroupSpec{IfExists: api.IfExistsKeep})
	e.must(err, "declaring the group")
	red := e.svc.(wisp.PolicyReducer)
	batch := func(what string, display bool, st api.Step) {
		_, err := s.Input(e.ctx, api.Batch{Steps: []api.Step{st}, Display: display})
		e.note("%s: %s", what, code(err))
	}
	writer := func(what string) {
		w, err := s.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter, Display: true})
		e.note("%s: %s", what, code(err))
		if err == nil {
			e.must(w.Close(e.ctx), "closing the writer")
		}
	}
	batch("free: display keys", true, api.Step{Text: "a"})
	writer("free: display writer")

	_, err = red.ReduceGroup(e.ctx, "d", api.GroupPolicy{Type: "keys"})
	e.must(err, "reducing to keys")
	batch("keys: display keys, echo unknown", true, api.Step{Text: "a"})
	e.feedSend(feed, api.FeedState{TTY: &api.TTY{Canonical: true, Echo: true}})
	batch("keys: display keys while echoing", true, api.Step{Text: "a"})
	e.feedSend(feed, api.FeedState{TTY: &api.TTY{Canonical: true, Echo: false}})
	batch("keys: display keys at a password prompt", true, api.Step{Text: "a"})
	e.feedSend(feed, api.FeedState{TTY: &api.TTY{Canonical: true, Echo: true}})
	writer("keys: display writer")
	viewer, err := s.Attach(e.ctx, api.AttachOptions{Display: true})
	e.must(err, "attaching a display viewer")

	_, err = red.ReduceGroup(e.ctx, "d", api.GroupPolicy{Type: "prompt"})
	e.must(err, "reducing to prompt")
	writer("prompt: display writer")
	_, err = viewer.Acquire(e.ctx, api.AcquireOptions{})
	e.note("prompt: a display viewer acquires: %s", code(err))
	batch("prompt: display keys", true, api.Step{Text: "a"})
	batch("prompt: display paste off the prompt", true, api.Step{Paste: "ls"})
	e.feedSend(feed, out("\x1b[?2004h\x1b]133;A\x07$ \x1b]133;B\x07"))
	batch("prompt: display paste of two lines", true, api.Step{Paste: "ls\npwd"})
	batch("prompt: display paste at the prompt", true, api.Step{Paste: "ls"})

	_, err = red.ReduceGroup(e.ctx, "d", api.GroupPolicy{Type: "none"})
	e.must(err, "reducing to none")
	batch("none: display paste", true, api.Step{Paste: "ls"})
	batch("none: unmarked keys", false, api.Step{Text: "a"})
	w, err := s.Attach(e.ctx, api.AttachOptions{Role: api.RoleWriter})
	e.note("none: unmarked writer: %s", code(err))
	if err == nil {
		e.note("none: unmarked writer types: %s", code(w.Send(e.ctx, api.Input{Data: []byte("a")})))
	}
}

// scenarioFilterStrict checks what output viewers with each filter get: the default removes clipboard operations
// (the session's clipboard policy holds them back), FilterQueries also queries, and FilterStrict also every string
// but titles and links, and the modes that change what the terminal sends.
func scenarioFilterStrict(e *env) {
	s, feed := e.bridge("f")
	opts := []struct {
		name string
		o    api.AttachOptions
	}{
		{"default", api.AttachOptions{}},
		{"queries", api.AttachOptions{FilterQueries: true}},
		{"strict", api.AttachOptions{FilterStrict: true}},
	}
	var as []wisp.Attachment
	for _, o := range opts {
		a, err := s.Attach(e.ctx, o.o)
		e.must(err, "attaching "+o.name)
		as = append(as, a)
	}
	e.feedSend(feed, out("text \x1b]0;title\x07\x1b]8;;https://example.com\x07link\x1b]8;;\x07 "+
		"\x1b]52;c;aGk=\x07\x1b[c\x1b[?1000h\x1b[?2004h\x1b]1337;File=x\x07\x1bPq#0\x1b\\ end\r\n"))
	e.must(as[0].Send(e.ctx, api.Mark{Label: "end"}), "marking")
	for i, a := range as {
		for _, line := range describe(e, a, "end") {
			e.note("%s: %s", opts[i].name, line)
		}
	}
}

// scenarioRecordingPaths checks where recordings may go: inside the recording directory for anyone who may record,
// outside it only on a service that allows such paths and only with the record.file action.
func scenarioRecordingPaths(e *env) {
	for _, allow := range []bool{false, true} {
		dir, elsewhere := e.t.TempDir(), e.t.TempDir()
		e.svc = e.with(recordDir{dir: dir, allowOutside: allow})
		n := 0
		path := func(base string) string {
			n++
			return filepath.Join(base, fmt.Sprintf("r%d.cast", n))
		}
		_, err := e.svc.Start(e.ctx, api.Spec{Name: "spec", Program: e.program(),
			Record: &api.RecordingSpec{Path: path(elsewhere)}})
		e.note("outside allowed %v, a spec recording outside: %s", allow, code(err))
		own := secret(e)
		s := e.pty(api.Spec{Name: "rec", Lock: &api.LockSpec{Tokens: []api.TokenSpec{
			{Label: "own", Role: api.RoleOwn, Secret: own}}}})
		for _, c := range []struct {
			who  string
			svc  wisp.Service
			base string
		}{
			{"the server inside", e.svc, dir},
			{"the server outside", e.svc, elsewhere},
			{"an owner inside", e.remote(own), dir},
			{"an owner outside", e.remote(own), elsewhere},
			{"a local owner outside", e.local(own), elsewhere},
		} {
			h := c.svc.Session(s.ID())
			_, err := h.StartRecording(e.ctx, api.RecordingSpec{Path: path(c.base)})
			e.note("outside allowed %v, %s: %s", allow, c.who, code(err))
			if err == nil {
				_, err := h.StopRecording(e.ctx)
				e.must(err, "stopping the recording")
			}
		}
	}
}
