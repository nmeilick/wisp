package service_test

import (
	"context"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
	"github.com/nmeilick/wisp/session"
)

func TestTopics(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	_, err := svc.Topics(ctx, "g", api.TopicOptions{})
	wantCode(t, err, api.CodeNoGroup)
	bridge(t, svc, api.Spec{Group: "g", Member: "m"})

	ctl, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicController})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close(ctx)
	if err := ctl.Send(ctx, api.Call{Topic: "q", ID: 7, Data: jsontext.Value(`1`)}); err != nil {
		t.Fatal(err)
	}
	if r := recv[api.Reply](t, ctl, nil); r.ReplyTo != 7 || code(r.Error) != api.CodeNotShown {
		t.Fatalf("a call without a keyboard display answered %+v", r)
	}
	if err := ctl.Send(ctx, api.Push{Topic: "state", Data: jsontext.Value(`{"n":1}`)}); err != nil {
		t.Fatal(err)
	}

	disp, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true})
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close(ctx)
	if p := recv[api.Push](t, disp, nil); p.Topic != "state" || string(p.Data) != `{"n":1}` {
		t.Fatalf("the retained push replayed as %+v", p)
	}
	st := recv(t, ctl, func(g api.GroupState) bool { return g.Displays == 1 })
	if st.Keyboard != disp.Ready().Client || st.Controllers != 1 {
		t.Fatalf("group state %+v", st)
	}

	if err := ctl.Send(ctx, api.Call{Topic: "q", ID: 9, Data: jsontext.Value(`"hi"`)}); err != nil {
		t.Fatal(err)
	}
	call := recv[api.Call](t, disp, nil)
	if err := disp.Send(ctx, api.Reply{ReplyTo: call.ID, Data: jsontext.Value(`"ok"`)}); err != nil {
		t.Fatal(err)
	}
	if r := recv[api.Reply](t, ctl, nil); r.ReplyTo != 9 || string(r.Data) != `"ok"` {
		t.Fatalf("reply %+v", r)
	}

	if err := disp.Send(ctx, api.Emit{Topic: "key", Data: jsontext.Value(`"x"`)}); err != nil {
		t.Fatal(err)
	}
	if e := recv[api.Emit](t, ctl, nil); e.Topic != "key" {
		t.Fatalf("emit %+v", e)
	}
	if err := ctl.Send(ctx, api.Emit{Topic: "key"}); err != nil {
		t.Fatal(err)
	}
	if e := recv[api.ErrorFrame](t, ctl, nil); code(e.Error) != api.CodeForbidden {
		t.Fatalf("a controller's emit answered %+v", e)
	}

	// A call pending on the keyboard display fails when the display leaves.
	if err := ctl.Send(ctx, api.Call{Topic: "q", ID: 11, Data: jsontext.Value(`1`)}); err != nil {
		t.Fatal(err)
	}
	recv[api.Call](t, disp, nil)
	disp.Close(ctx)
	if r := recv(t, ctl, func(r api.Reply) bool { return r.ReplyTo == 11 }); code(r.Error) != api.CodeNotShown {
		t.Fatalf("pending call answered %+v", r)
	}
	gi, err := svc.Group(ctx, "g")
	if err != nil || !slices.Equal(gi.Topics, []string{"state"}) || len(gi.Sessions) != 1 {
		t.Fatalf("Group = %+v, %v", gi, err)
	}
}

func TestPutGroupReconciles(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	prog := shellProgram(t)
	spec := api.GroupSpec{Members: []api.MemberSpec{{Member: "a", Program: prog}, {Member: "b", Program: prog},
		{Member: "c", Program: prog, Later: true}}}
	gi, created, err := svc.PutGroupCreated(ctx, "g", spec)
	if err != nil || !created || !gi.Declared {
		t.Fatalf("PutGroup = %+v, %v, %v", gi, created, err)
	}
	members := func(gi api.GroupInfo) []string {
		var out []string
		for _, s := range gi.Sessions {
			out = append(out, s.Member+":"+string(s.State))
		}
		return out
	}
	if got := members(gi); !slices.Equal(got, []string{"a:running", "b:running"}) {
		t.Fatalf("members %q", got)
	}

	spec.Members = spec.Members[:1]
	gi, created, err = svc.PutGroupCreated(ctx, "g", spec)
	if err != nil || created {
		t.Fatalf("second PutGroup = %+v, %v, %v", gi, created, err)
	}
	if got := members(gi); !slices.Equal(got, []string{"a:running"}) {
		t.Fatalf("members after dropping b: %q", got)
	}
	wantCode(t, svc.DeleteGroup(ctx, "g", api.RemoveOptions{}), api.CodeRunning)
	if err := svc.DeleteGroup(ctx, "g", api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Group(ctx, "g")
	wantCode(t, err, api.CodeNoGroup)
	if list, _ := svc.List(ctx, api.Filter{}); len(list) != 0 {
		t.Fatalf("sessions left after deleting the group: %+v", list)
	}
}

// TestPutGroupKeepNeverRemoves checks that a create-only declaration keeps the sessions it does not list, such as a
// host's own windows, and that repeating it changes nothing.
func TestPutGroupKeepNeverRemoves(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Group: "g", Member: "win"})
	spec := api.GroupSpec{IfExists: api.IfExistsKeep, Policy: api.GroupPolicy{Type: "keys"},
		Members: []api.MemberSpec{{Member: "a", Program: shellProgram(t)}}}
	gi, created, err := svc.PutGroupCreated(ctx, "g", spec)
	if err != nil || created || !gi.Declared || gi.Policy.Type != "keys" {
		t.Fatalf("PutGroup = %+v, %v, %v", gi, created, err)
	}
	members := func(gi api.GroupInfo) []string {
		var out []string
		for _, s := range gi.Sessions {
			out = append(out, s.Member)
		}
		slices.Sort(out)
		return out
	}
	if got := members(gi); !slices.Equal(got, []string{"a", "win"}) {
		t.Fatalf("members %q", got)
	}
	gi, created, err = svc.PutGroupCreated(ctx, "g", api.GroupSpec{IfExists: api.IfExistsKeep})
	if err != nil || created || gi.Policy.Type != "keys" || len(gi.Members) != 1 {
		t.Fatalf("repeated PutGroup = %+v, %v, %v", gi, created, err)
	}
	if got := members(gi); !slices.Equal(got, []string{"a", "win"}) {
		t.Fatalf("members after the repeat %q", got)
	}
}

func TestPutGroupPolicyNeedsDefine(t *testing.T) {
	var asked []api.Action
	svc := newService(t, func(c *service.Config) {
		c.Authorizer = wisp.AuthorizerFunc(func(_ context.Context, _ api.Principal, a api.Action, _ api.Target) error {
			asked = append(asked, a)
			if a == api.ActionGroupDefine {
				return api.Errorf(api.CodeForbidden, "no")
			}
			return nil
		})
	})
	ctx := ctxT(t)
	v := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "h"})
	if _, err := v.PutGroup(ctx, "g", api.GroupSpec{Policy: api.GroupPolicy{Type: "keys"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := v.PutGroup(ctx, "g", api.GroupSpec{Policy: api.GroupPolicy{Type: "none"}}); err != nil {
		t.Fatalf("lowering the policy: %v", err)
	}
	_, err := v.PutGroup(ctx, "g", api.GroupSpec{Policy: api.GroupPolicy{Type: "free"}})
	wantCode(t, err, api.CodeForbidden)
	if !slices.Contains(asked, api.ActionGroupDefine) {
		t.Fatal("raising the policy did not ask for group.define")
	}
}

func TestSelfEndpoint(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	s, err := svc.Start(ctx, api.Spec{Program: shellProgram(t), Policy: api.Policy{SelfMeta: []string{"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Wait(ctx, api.Until{Any: []api.Condition{{Regex: `READY wtk_\S+`}}, View: &api.ViewSpec{},
		Timeout: api.Duration(10 * time.Second)})
	if err != nil || res.Outcome != api.OutcomeMet {
		t.Fatalf("wait = %+v, %v", res, err)
	}
	var cred string
	for _, f := range strings.Fields(res.Screen.Text) {
		if len(f) > 4 && f[:4] == api.TokenPrefix {
			cred = f
		}
	}
	self := svc.As(api.Principal{Kind: api.PrincipalSelf, Tokens: []string{cred}}).(wisp.Selfer)
	in, err := self.PatchSelf(ctx, api.SelfPatch{Meta: map[string]*string{"status": strp("busy")}})
	if err != nil || in.ID != s.ID() || in.Meta["status"] != "busy" {
		t.Fatalf("PatchSelf = %+v, %v", in, err)
	}
	_, err = self.PatchSelf(ctx, api.SelfPatch{Meta: map[string]*string{"other": strp("x")}})
	wantCode(t, err, api.CodeForbidden)
	_, err = svc.As(api.Principal{Kind: api.PrincipalSelf, Tokens: []string{"wrong"}}).(wisp.Selfer).Self(ctx)
	wantCode(t, err, api.CodeUnauthorized)
	_, err = svc.As(api.Principal{Kind: api.PrincipalSelf, Tokens: []string{cred}}).List(ctx, api.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.As(api.Principal{Kind: api.PrincipalSelf, Tokens: []string{cred}}).Session(s.ID()).Status(ctx)
	wantCode(t, err, api.CodeForbidden)
}

// gatedBackend holds every start until its gate closes.
type gatedBackend struct {
	service.InProcess
	entered chan struct{}
	gate    chan struct{}
}

func (b *gatedBackend) Start(ctx context.Context, cfg session.Config) (service.BackendSession, error) {
	close(b.entered)
	<-b.gate
	return b.InProcess.Start(ctx, cfg)
}

// A member whose start began before its locked group was deleted does not register: the group stays gone, and no
// member of it runs open.
func TestStartIntoDeletedGroupFails(t *testing.T) {
	be := &gatedBackend{entered: make(chan struct{}), gate: make(chan struct{})}
	svc := newService(t, func(c *service.Config) { c.Backend = be })
	ctx := ctxT(t)
	if _, err := svc.PutGroup(ctx, "g", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, newSecret(t)))}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := svc.Start(ctx, api.Spec{Group: "g", Member: "m", Transport: api.TransportBridge})
		done <- err
	}()
	<-be.entered
	if err := svc.DeleteGroup(ctx, "g", api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	close(be.gate)
	wantCode(t, <-done, api.CodeBusy)
	if list, _ := svc.List(ctx, api.Filter{}); len(list) != 0 {
		t.Fatalf("sessions after the delete: %+v", list)
	}
	_, err := svc.Group(ctx, "g")
	wantCode(t, err, api.CodeNoGroup)
}

// TestDisplayInputFollowsGroupTypePolicy checks that input a group display marks as its own obeys the group's Type
// policy on the server, while the same principal's unmarked input does not.
func TestDisplayInputFollowsGroupTypePolicy(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	gi, err := svc.PutGroup(ctx, "g", api.GroupSpec{Policy: api.GroupPolicy{Type: "none"},
		Members: []api.MemberSpec{{Member: "a", Program: shellProgram(t)}}})
	if err != nil || len(gi.Sessions) != 1 {
		t.Fatalf("PutGroup = %+v, %v", gi, err)
	}
	s := svc.Session(gi.Sessions[0].ID)
	waitText(t, s, "READY")
	line := api.Batch{Steps: []api.Step{{Text: "x"}}}
	if _, err := s.Input(ctx, line); err != nil {
		t.Fatalf("unmarked input: %v", err)
	}
	line.Display = true
	_, err = s.Input(ctx, line)
	wantCode(t, err, api.CodeRefused)
	_, err = s.Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Display: true})
	wantCode(t, err, api.CodeRefused)
	a, err := s.Attach(ctx, api.AttachOptions{Display: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close(ctx)
	_, err = a.Acquire(ctx, api.AcquireOptions{})
	wantCode(t, err, api.CodeRefused)
}
