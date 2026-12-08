package client_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/client"
	"github.com/nmeilick/wisp/httpapi"
	"github.com/nmeilick/wisp/wisptest"
)

// serve runs an ambient httpapi server for svc on a local listener and returns a client connected to it.
func serve(t *testing.T, svc wisp.Service, tokens ...string) *client.Client {
	t.Helper()
	l, target := testListener(t)
	h := httpapi.New(svc, httpapi.Options{})
	srv := httpapi.NewServer(h, nil)
	go srv.Serve(l)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx)
		_ = srv.Shutdown(ctx)
	})
	target.Tokens = tokens
	c, err := client.Dial(testCtx(t), target)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// must returns v, or fails the test by panicking with err; Go cannot pass a call's two results next to t.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func wantCode(t *testing.T, err error, code api.Code) {
	t.Helper()
	if !errors.Is(err, code) {
		t.Fatalf("got %v, want %s", err, code)
	}
}

// recvUntil reads frames until one satisfies ok.
func recvUntil[S interface {
	Recv(context.Context) (api.Frame, error)
}](t *testing.T, s S, ok func(api.Frame) bool) api.Frame {
	t.Helper()
	ctx := testCtx(t)
	for {
		f, err := s.Recv(ctx)
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		if ok(f) {
			return f
		}
	}
}

func is[T api.Frame](f api.Frame) bool { _, ok := f.(T); return ok }

func TestSessionResources(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	owner, _ := api.NewToken(nil)
	c := serve(t, svc, owner)
	ctx := testCtx(t)

	if d := c.Discovery(); d.Listener != api.ListenerAmbient || d.Product != "wisp" {
		t.Fatalf("discovery = %+v", d)
	}
	s := must(c.Start(ctx, api.Spec{Name: "build", Meta: map[string]string{"team": "a"},
		Program: api.Program{Argv: []string{"make"}}}))
	sc := svc.Script(s.ID())
	for _, ref := range []string{"build", "1", string(s.ID())} {
		if id := must(c.Resolve(ctx, ref)); id != s.ID() {
			t.Errorf("resolve %s = %s", ref, id)
		}
	}
	if l := must(c.List(ctx, api.Filter{Meta: map[string]string{"team": "a"}})); len(l) != 1 {
		t.Errorf("list = %d sessions", len(l))
	}
	if l := must(c.List(ctx, api.Filter{Match: "x*"})); len(l) != 0 {
		t.Errorf("filtered list = %d sessions", len(l))
	}

	info := must(s.Patch(ctx, api.SessionPatch{Name: api.Some("web"), Attention: api.Some("look")}))
	if info.Name != "web" || info.Attention.Flag != "look" {
		t.Errorf("patch gave %+v", info)
	}
	sc.SetScreen("one\ntwo\nthree\n")
	scr := must(s.Screen(ctx, api.ViewSpec{Tail: 2}))
	if scr.Text != "two\nthree" {
		t.Errorf("screen tail = %q", scr.Text)
	}
	grid := must(s.Screen(ctx, api.ViewSpec{Format: api.FormatGrid, Region: &api.Region{Row: 2, Col: 1, Rows: 1, Cols: 2}}))
	if grid.Grid == nil || len(grid.Grid.Lines) != 1 || grid.Grid.Lines[0].Runs[0].Text != "tw" {
		t.Errorf("grid region = %+v", grid.Grid)
	}

	in := must(s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "ls"}, {Keys: []string{"enter"}}}}))
	if in.InputSeq != 1 || len(sc.Inputs()) != 1 {
		t.Errorf("input = %+v, inputs %d", in, len(sc.Inputs()))
	}
	stale := uint64(0)
	_, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}, Require: api.Require{InputSeq: &stale}})
	wantCode(t, err, api.CodeStale)

	go func() {
		time.Sleep(20 * time.Millisecond)
		sc.Print("done\r\n")
	}()
	res := must(s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "done"}}, View: &api.ViewSpec{Tail: 1}}))
	if res.Outcome != api.OutcomeMet || res.Screen == nil || res.Screen.Text != "done" {
		t.Errorf("wait = %+v", res)
	}
	res = must(s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "never"}}, Timeout: api.Duration(30 * time.Millisecond)}))
	if res.Outcome != api.OutcomeTimeout {
		t.Errorf("wait without match = %s", res.Outcome)
	}

	if err := s.Resize(ctx, 100, 30); err != nil {
		t.Fatal(err)
	}
	if info := must(s.Ack(ctx, api.Ack{})); info.Terminal.Cols != 100 || info.Attention.Seen.Seq == 0 {
		t.Errorf("after resize and ack: %+v %+v", info.Terminal, info.Attention.Seen)
	}

	sc.AddCommand(api.Command{Line: "a"})
	sc.AddCommand(api.Command{Line: "b"})
	if cmds := must(s.Commands(ctx, api.CommandsQuery{Last: 1})); len(cmds) != 1 || cmds[0].Line != "b" {
		t.Errorf("commands = %+v", cmds)
	}

	if err := s.PutAlert(ctx, api.Alert{Name: "err", When: api.Condition{Regex: "error"}}); err != nil {
		t.Fatal(err)
	}
	if a := must(s.Alerts(ctx)); len(a) != 1 || a[0].Name != "err" {
		t.Errorf("alerts = %+v", a)
	}
	if err := s.DeleteAlert(ctx, "err"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.DeleteAlert(ctx, "err"), api.CodeNoAlert)

	if r := must(s.StartRecording(ctx, api.RecordingSpec{})); !r.Active || r.Format != api.RecordCast {
		t.Errorf("start recording = %+v", r)
	}
	if err := s.MarkRecording(ctx, api.MarkRequest{Label: "here"}); err != nil {
		t.Fatal(err)
	}
	if r := must(s.RotateRecording(ctx)); r.Previous == nil {
		t.Errorf("rotate = %+v", r)
	}
	if r := must(s.StopRecording(ctx)); r.Reason != api.RecordRequest || len(r.Segments) != 2 {
		t.Errorf("stop recording = %+v", r)
	}
	if r := must(s.Recording(ctx)); r.Active {
		t.Errorf("recording still active")
	}
	wantCode(t, s.MarkRecording(ctx, api.MarkRequest{Label: "x"}), api.CodeNoRecording)

	// Only a locked session has tokens; the client keeps its access through the own token it presents.
	lock := api.LockSpec{Tokens: []api.TokenSpec{{Label: "own", Role: api.RoleOwn, Secret: owner}}}
	if info := must(s.(wisp.Locker).Lock(ctx, lock)); !info.Locked {
		t.Errorf("lock = %+v", info)
	}
	tk := s.(wisp.TokenKeeper)
	secret, _ := api.NewToken(nil)
	if ti := must(tk.AddToken(ctx, api.TokenSpec{Label: "ro", Role: api.RoleWatch, Secret: secret})); ti.Label != "ro" {
		t.Errorf("add token = %+v", ti)
	}
	if l := must(tk.Tokens(ctx)); len(l) != 2 {
		t.Errorf("tokens = %+v", l)
	}
	if err := tk.DeleteToken(ctx, "ro"); err != nil {
		t.Fatal(err)
	}

	a := must(s.Attach(ctx, api.AttachOptions{Label: "viewer"}))
	clients := must(s.Clients(ctx))
	if len(clients) != 1 || clients[0].ID != a.Ready().Client {
		t.Fatalf("clients = %+v", clients)
	}
	if err := s.Detach(ctx, clients[0].ID); err != nil {
		t.Fatal(err)
	}
	if end := recvUntil(t, a, is[api.End]).(api.End); end.Reason != api.EndDetached {
		t.Errorf("detached stream ended with %s", end.Reason)
	}
	wantCode(t, s.Detach(ctx, clients[0].ID), api.CodeNoClient)

	_, err = s.Respawn(ctx, api.RespawnOptions{})
	wantCode(t, err, api.CodeRunning)
	wantCode(t, s.Remove(ctx, api.RemoveOptions{}), api.CodeRunning)
	if err := s.Stop(ctx, api.StopOptions{}); err != nil {
		t.Fatal(err)
	}
	if info := must(s.Respawn(ctx, api.RespawnOptions{})); info.Process.State != api.StateRunning {
		t.Errorf("respawn state = %s", info.Process.State)
	}
	if err := s.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Status(ctx)
	wantCode(t, err, api.CodeNoSession)
	if !errors.Is(err, api.ClassNotFound) {
		t.Errorf("no_session is not class not_found: %v", err)
	}
	_, err = c.Resolve(ctx, "web")
	wantCode(t, err, api.CodeNoSession)
}

func TestErrorsCrossTheWire(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	c := serve(t, svc)
	ctx := testCtx(t)
	_, err := c.Start(ctx, api.Spec{Name: "x", Program: api.Program{Argv: []string{"sh"}}, Cols: 5000})
	e, ok := errors.AsType[*api.Error](err)
	if !ok || e.Code != api.CodeBadRequest || e.Field != "cols" || e.Class != api.ClassInvalid {
		t.Fatalf("invalid spec gave %#v", err)
	}
	must(c.Start(ctx, api.Spec{Name: "x", Program: api.Program{Argv: []string{"sh"}}}))
	_, err = c.Start(ctx, api.Spec{Name: "x", Program: api.Program{Argv: []string{"sh"}}})
	wantCode(t, err, api.CodeExists)
	kept, created, err := c.StartCreated(ctx, api.Spec{Name: "x", IfExists: api.IfExistsKeep,
		Program: api.Program{Argv: []string{"sh"}}})
	if err != nil || created {
		t.Fatalf("if_exists keep: created %v, %v", created, err)
	}
	if info := must(kept.Status(ctx)); info.Number != 1 {
		t.Errorf("if_exists keep started a new session %d", info.Number)
	}
	for i, want := range []bool{true, false} {
		if _, created, err := c.PutGroupCreated(ctx, "g", api.GroupSpec{}); err != nil || created != want {
			t.Errorf("put group #%d: created %v, %v", i+1, created, err)
		}
	}
	_, err = c.Group(ctx, "nope")
	wantCode(t, err, api.CodeNoGroup)
	_, err = c.Self(ctx)
	wantCode(t, err, api.CodeUnauthorized) // no self credential presented
}

func TestAttachStream(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	c := serve(t, svc)
	ctx := testCtx(t)
	s := must(c.Start(ctx, api.Spec{Name: "sh", Program: api.Program{Argv: []string{"sh"}}}))
	sc := svc.Script(s.ID())
	sc.SetScreen("$ ")

	a := must(s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Label: "me"}))
	if r := a.Ready(); r.Role != api.RoleWriter || r.Session == nil || r.Session.ID != s.ID() {
		t.Fatalf("ready = %+v", r)
	}
	if reset := recvUntil(t, a, is[api.Reset]).(api.Reset); reset.Redraw != 2 {
		t.Errorf("reset = %+v", reset)
	}
	if rd := recvUntil(t, a, is[api.Redraw]).(api.Redraw); string(rd.Data) != "$ " {
		t.Errorf("redraw = %q", rd.Data)
	}
	sc.Print("hi")
	if out := recvUntil(t, a, is[api.Output]).(api.Output); string(out.Data) != "hi" {
		t.Errorf("output = %q", out.Data)
	}
	if err := a.Send(ctx, api.Input{Data: []byte("ls\r")}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(ctx, api.Resize{Cols: 90, Rows: 20}); err != nil {
		t.Fatal(err)
	}
	if rs := recvUntil(t, a, is[api.Resized]).(api.Resized); rs.Cols != 90 {
		t.Errorf("resized = %+v", rs)
	}
	if string(sc.Typed()) != "ls\r" {
		t.Errorf("typed = %q", sc.Typed())
	}

	v := must(s.Attach(ctx, api.AttachOptions{}))
	_, err := v.Acquire(ctx, api.AcquireOptions{})
	wantCode(t, err, api.CodeBusy)
	if w := must(v.Acquire(ctx, api.AcquireOptions{Force: true, Label: "taker"})); w.Change != api.WriterAcquired {
		t.Errorf("forced acquire = %+v", w)
	}
	if w := recvUntil(t, a, is[api.Writer]).(api.Writer); w.Change != api.WriterTaken || w.Writer.Label != "taker" {
		t.Errorf("displaced writer got %+v", w)
	}
	if err := v.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := v.Send(ctx, api.Input{Data: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	recvUntil(t, v, func(f api.Frame) bool { // the busy acquire's error frame comes first
		ef, ok := f.(api.ErrorFrame)
		return ok && errors.Is(ef.Error, api.CodeForbidden)
	})
	if err := v.Close(ctx); err != nil {
		t.Fatal(err)
	}

	live := must(s.Attach(ctx, api.AttachOptions{Role: api.RolePreview, Timestamps: true,
		Frames: []string{api.TypeCommand}}))
	if live.Ready().Role != api.RolePreview {
		t.Errorf("live recording role = %s", live.Ready().Role)
	}
	sc.Exit(3)
	if ex := recvUntil(t, a, is[api.Exited]).(api.Exited); ex.Code == nil || *ex.Code != 3 {
		t.Errorf("exit = %+v", ex)
	}
	if end := recvUntil(t, a, is[api.End]).(api.End); end.Reason != api.EndExited {
		t.Errorf("end = %+v", end)
	}
	if _, err := a.Recv(ctx); err != io.EOF {
		t.Errorf("recv after end = %v", err)
	}
	_ = live.Close(ctx)
}

func TestFeedAndLeaseStreams(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	c := serve(t, svc)
	ctx := testCtx(t)

	b := must(c.Start(ctx, api.Spec{Name: "br", Transport: api.TransportBridge}))
	f := must(b.Feed(ctx, api.FeedOptions{}))
	if err := f.Send(ctx, api.Output{Data: []byte("prompt> ")}); err != nil {
		t.Fatal(err)
	}
	must(b.Wait(ctx, api.Until{Any: []api.Condition{{Text: "prompt>"}}}))
	must(b.Input(ctx, api.Batch{Steps: []api.Step{{Text: "q"}}}))
	if in := recvUntil(t, f, is[api.Input]).(api.Input); string(in.Data) != "q" {
		t.Errorf("feed input = %q", in.Data)
	}
	code := 0
	if err := f.Send(ctx, api.Exited{Exit: api.Exit{Code: &code}}); err != nil {
		t.Fatal(err)
	}
	if end := recvUntil(t, f, is[api.End]).(api.End); end.Reason != api.EndExited {
		t.Errorf("feed end = %+v", end)
	}

	l := must(c.Start(ctx, api.Spec{Name: "leased", Lease: true, Program: api.Program{Argv: []string{"sh"}}}))
	if st := must(l.Status(ctx)); st.Process.State != api.StatePending {
		t.Errorf("leased session state = %s", st.Process.State)
	}
	lease := must(l.Lease(ctx, api.LeaseOptions{Label: "holder"}))
	if lease.Ready().Heartbeat == 0 {
		t.Errorf("lease ready has no heartbeat")
	}
	if err := lease.Close(ctx); err != nil {
		t.Fatal(err)
	}
	st := must(l.Status(ctx))
	if st.Process.State != api.StateEnded || st.Process.Exit.EndedBy != api.EndedByLease {
		t.Errorf("after lease close: %+v", st.Process)
	}
}

func TestEventsAndTopics(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	c := serve(t, svc)
	ctx := testCtx(t)
	s := must(c.Start(ctx, api.Spec{Name: "a", Program: api.Program{Argv: []string{"sh"}}}))
	ev := must(c.Events(ctx, api.EventFilter{Match: "a"}))
	if up := recvUntil(t, ev, is[api.Upsert]).(api.Upsert); up.ID != s.ID() {
		t.Errorf("snapshot upsert = %+v", up)
	}
	recvUntil(t, ev, is[api.Synced])
	svc.Script(s.ID()).Bell()
	if h := recvUntil(t, ev, is[api.Happened]).(api.Happened); h.Kind != api.EventBell {
		t.Errorf("happened = %+v", h)
	}
	if err := s.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if g := recvUntil(t, ev, is[api.Gone]).(api.Gone); g.Reason != api.GoneRemoved {
		t.Errorf("gone = %+v", g)
	}
	if err := ev.Close(ctx); err != nil {
		t.Fatal(err)
	}

	g := must(c.PutGroup(ctx, "dev", api.GroupSpec{Members: []api.MemberSpec{{Member: "db",
		Program: api.Program{Argv: []string{"db"}}}}}))
	if len(g.Sessions) != 1 || !g.Declared {
		t.Fatalf("group = %+v", g)
	}
	if id := must(c.Resolve(ctx, "dev/db")); id != g.Sessions[0].ID {
		t.Errorf("member resolves to %s", id)
	}
	if gs := must(c.Groups(ctx)); len(gs) != 1 {
		t.Errorf("groups = %+v", gs)
	}
	ctl := must(c.Topics(ctx, "dev", api.TopicOptions{Role: api.TopicController}))
	disp := must(c.Topics(ctx, "dev", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true}))
	if err := ctl.Send(ctx, api.Push{Topic: "state", Data: jsontext.Value(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}
	if p := recvUntil(t, disp, is[api.Push]).(api.Push); string(p.Data) != `{"n":1}` {
		t.Errorf("push = %s", p.Data)
	}
	if err := ctl.Send(ctx, api.Call{Topic: "ask", ID: 7, Data: jsontext.Value(`"q"`)}); err != nil {
		t.Fatal(err)
	}
	call := recvUntil(t, disp, is[api.Call]).(api.Call)
	if err := disp.Send(ctx, api.Reply{ReplyTo: call.ID, Data: jsontext.Value(`"a"`)}); err != nil {
		t.Fatal(err)
	}
	if r := recvUntil(t, ctl, is[api.Reply]).(api.Reply); r.ReplyTo != 7 || string(r.Data) != `"a"` {
		t.Errorf("reply = %+v", r)
	}
	_ = disp.Close(ctx)
	_ = ctl.Close(ctx)
	wantCode(t, c.DeleteGroup(ctx, "dev", api.RemoveOptions{}), api.CodeRunning)
	if err := c.DeleteGroup(ctx, "dev", api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonAndSelf(t *testing.T) {
	svc := wisptest.New(wisptest.Options{})
	c := serve(t, svc)
	ctx := testCtx(t)
	s := must(c.Start(ctx, api.Spec{Name: "p", Program: api.Program{Argv: []string{"sh"}},
		Policy: api.Policy{SelfMeta: []string{"status"}}}))
	if d := must(c.Daemon(ctx)); d.Sessions.Running != 1 {
		t.Errorf("daemon = %+v", d)
	}
	if err := c.Shutdown(ctx, api.ShutdownRequest{IfIdle: true}); err != nil {
		t.Fatal(err)
	}
	if sd := svc.Shutdowns(); len(sd) != 1 || !sd[0].IfIdle {
		t.Errorf("shutdowns = %+v", sd)
	}

	self := serve(t, svc, svc.SelfToken(s.ID()))
	if info := must(self.Self(ctx)); info.ID != s.ID() {
		t.Errorf("self = %s", info.ID)
	}
	v := "busy"
	if info := must(self.PatchSelf(ctx, api.SelfPatch{Meta: map[string]*string{"status": &v}})); info.Meta["status"] != "busy" {
		t.Errorf("self patch = %+v", info.Meta)
	}
	_, err := self.PatchSelf(ctx, api.SelfPatch{Meta: map[string]*string{"other": &v}})
	wantCode(t, err, api.CodeForbidden)
	if e, _ := errors.AsType[*api.Error](err); e == nil || e.Field != "meta.other" {
		t.Errorf("self patch of a key outside the allowlist: %v", err)
	}
}

func TestDialRefusesForeignServer(t *testing.T) {
	l, target := testListener(t)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"product":"other","api":"v9"}`))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	_, err := client.Dial(testCtx(t), target)
	if err == nil || !strings.Contains(err.Error(), "other") {
		t.Fatalf("dial of a foreign server: %v", err)
	}
}
