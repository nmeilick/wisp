package service_test

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

func TestReduceGroupOnlyLowers(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	gi, err := svc.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "prompt"})
	if err != nil || gi.Policy.Type != "prompt" {
		t.Fatalf("lowering type: %+v %v", gi.Policy, err)
	}
	_, err = svc.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "free", Read: "none"})
	wantCode(t, err, api.CodeRefused)
	if gi, _ := svc.Group(ctx, "g"); gi.Policy.Type != "prompt" || gi.Policy.Read != "" {
		t.Fatalf("a refused reduce changed the policy to %+v", gi.Policy)
	}
}

// operator may do everything on groups except group.define, as an operate token may.
func operator() wisp.Authorizer {
	return wisp.AuthorizerFunc(func(_ context.Context, p api.Principal, a api.Action, _ api.Target) error {
		if p.Kind == api.PrincipalHost && (a == api.ActionGroupDefine || a == api.ActionSpawn) {
			return api.Errorf(api.CodeForbidden, "%s needs more than operate", a)
		}
		if p.ID == "suggest" && a == api.ActionControl {
			return api.Errorf(api.CodeForbidden, "control needs operate")
		}
		return nil
	})
}

func TestReductionsStickOnUndeclaredGroups(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.Authorizer = operator() })
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	if _, err := svc.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "none"}); err != nil {
		t.Fatal(err)
	}
	op := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "op"})
	_, err := op.PutGroup(ctx, "g", api.GroupSpec{})
	if code(err) != api.CodeForbidden || !strings.Contains(err.Error(), "group.define") {
		t.Fatalf("raising a reduction back with control only: %v", err)
	}
}

func TestReducedPolicyReachesDisplays(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	disp, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicDisplay})
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close(ctx)
	if _, err := svc.ReduceGroup(ctx, "g", api.GroupPolicy{Type: "prompt"}); err != nil {
		t.Fatal(err)
	}
	recv(t, disp, func(g api.GroupState) bool { return g.Policy != nil && g.Policy.Type == "prompt" })
}

func TestExtensionSourcesGoOnlyToDisplaysThatMayControl(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.Authorizer = operator() })
	ctx := ctxT(t)
	if _, err := svc.PutGroup(ctx, "g", api.GroupSpec{Extensions: []api.Extension{{Name: "bar", Source: "x"}}}); err != nil {
		t.Fatal(err)
	}
	ask := api.TopicOptions{Role: api.TopicDisplay, Extensions: true}
	disp, err := svc.Topics(ctx, "g", ask)
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close(ctx)
	if x := disp.Ready().Extensions; len(x) != 1 || x[0].Source != "x" {
		t.Fatalf("the operator's display got %+v", x)
	}
	sd, err := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "suggest"}).Topics(ctx, "g", ask)
	if err != nil {
		t.Fatal(err)
	}
	defer sd.Close(ctx)
	if x := sd.Ready().Extensions; len(x) != 0 {
		t.Fatalf("a suggest-only display got the sources: %+v", x)
	}
}

func TestStateTopicsAndTheKeyboard(t *testing.T) {
	svc := newService(t, func(c *service.Config) { c.Authorizer = operator() })
	ctx := ctxT(t)
	if _, err := svc.PutGroup(ctx, "g", api.GroupSpec{Extensions: []api.Extension{{Name: "bar", Source: "x"}}}); err != nil {
		t.Fatal(err)
	}
	disp, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true})
	if err != nil {
		t.Fatal(err)
	}
	defer disp.Close(ctx)
	// A suggest-only display that forces the keyboard shows the group without it.
	suggest := svc.As(api.Principal{Kind: api.PrincipalHost, ID: "suggest"})
	sd, err := suggest.Topics(ctx, "g", api.TopicOptions{Role: api.TopicDisplay, Keyboard: true, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sd.Close(ctx)
	if st := recv[api.GroupState](t, sd, nil); st.Keyboard != disp.Ready().Client {
		t.Fatalf("the suggest-only display took the keyboard: %+v", st)
	}
	for _, topic := range []string{"other", api.StateTopicPrefix + "undeclared"} {
		if err := disp.Send(ctx, api.Push{Topic: topic, Data: jsontext.Value(`1`)}); err != nil {
			t.Fatal(err)
		}
		if e := recv[api.ErrorFrame](t, disp, nil); code(e.Error) != api.CodeForbidden {
			t.Fatalf("a display pushed %s: %+v", topic, e)
		}
	}
	state := api.StateTopicPrefix + "bar"
	if err := disp.Send(ctx, api.Push{Topic: state, Data: jsontext.Value(`{"front":"m"}`)}); err != nil {
		t.Fatal(err)
	}
	next, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicDisplay})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close(ctx)
	if p := recv[api.Push](t, next, nil); p.Topic != state || string(p.Data) != `{"front":"m"}` {
		t.Fatalf("the next display got %+v", p)
	}
}

func TestRetainedPushesAreBounded(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	bridge(t, svc, api.Spec{Group: "g", Member: "m"})
	ctl, err := svc.Topics(ctx, "g", api.TopicOptions{Role: api.TopicController})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close(ctx)
	for i := range 257 {
		if err := ctl.Send(ctx, api.Push{Topic: fmt.Sprintf("t%d", i), Data: jsontext.Value(`1`)}); err != nil {
			t.Fatal(err)
		}
	}
	if e := recv[api.ErrorFrame](t, ctl, nil); code(e.Error) != api.CodeLimit {
		t.Fatalf("push 257 answered %+v", e)
	}
	// A controller clears a topic with null, which makes room again.
	for _, p := range []api.Push{{Topic: "t0", Data: jsontext.Value(`null`)}, {Topic: "fresh", Data: jsontext.Value(`1`)}} {
		if err := ctl.Send(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	waitGroup(t, svc, func(g api.GroupInfo) bool {
		return slices.Contains(g.Topics, "fresh") && !slices.Contains(g.Topics, "t0")
	})
}

func waitGroup(t *testing.T, svc wisp.Service, ok func(api.GroupInfo) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		g, err := svc.Group(ctxT(t), "g")
		if err == nil && ok(g) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("group never got there: %+v %v", g, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
