package service_test

import (
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/session/sessiontest"
)

// TestPauseHidesSessionFromAssistants checks the pause: a person with operate pauses the assistants, whose streams
// end and whose calls fail with paused until the person resumes; the assistant cannot resume itself, and afterwards
// it never sees the commands that ran meanwhile.
func TestPauseHidesSessionFromAssistants(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	// A bridge gets its output from the test, so the marks below reach the terminal on every platform (ConPTY
	// re-renders what a program prints).
	sug := newSecret(t)
	if _, err := svc.AddDaemonToken(ctx, tok("s", api.RoleSuggest, sug)); err != nil {
		t.Fatal(err)
	}
	s := bridge(t, local(svc), api.Spec{})
	person := local(svc).Session(s.ID())
	feed, err := person.Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer feed.Close(ctx)
	asst := remote(svc, sug).Session(s.ID())
	att, err := asst.Attach(ctx, api.AttachOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// An events stream the assistant does not read during the pause must not deliver it afterwards.
	ev, err := remote(svc, sug).Events(ctx, api.EventFilter{Sessions: []api.ID{s.ID()}, Kinds: []api.EventKind{api.EventBell}})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close(ctx)
	if _, err := person.Patch(ctx, api.SessionPatch{Paused: api.Some(true)}); err != nil {
		t.Fatal(err)
	}
	wantRevoked(t, att)
	_, err = asst.Status(ctx)
	wantCode(t, err, api.CodePaused)
	_, err = asst.Patch(ctx, api.SessionPatch{Paused: api.Some(false)})
	wantCode(t, err, api.CodePaused)

	// A bell and a command record that ends while paused.
	marks := "\a\x1b]133;A\x07$ \x1b]133;B\x07ls\r\n\x1b]133;C\x07a\r\n\x1b]133;D;0\x07"
	if err := feed.Send(ctx, api.Output{Data: []byte(marks)}); err != nil {
		t.Fatal(err)
	}
	sessiontest.WaitFor(t, 10*time.Second, "the record", func() bool {
		got, _ := person.Commands(ctx, api.CommandsQuery{})
		return len(got) == 1
	})
	in, err := person.Patch(ctx, api.SessionPatch{Paused: api.Some(false)})
	if err != nil || in.Attention.Assistant.Paused || in.Attention.Assistant.Unseen != 1 {
		t.Fatalf("resume: %+v, %v", in.Attention, err)
	}
	for {
		f, err := ev.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := f.(api.Happened); ok {
			t.Fatalf("the assistant got an event of the pause: %+v", h)
		}
		if u, ok := f.(api.Upsert); ok && u.Session.Attention != nil && u.Session.Attention.Assistant.Unseen == 1 &&
			!u.Session.Attention.Assistant.Paused {
			break
		}
		if _, ok := f.(api.End); ok {
			break
		}
	}
	if got, err := asst.Commands(ctx, api.CommandsQuery{}); err != nil || len(got) != 0 {
		t.Fatalf("assistant's records %+v, %v", got, err)
	}
	if got, err := person.Commands(ctx, api.CommandsQuery{}); err != nil || len(got) != 1 || !got[0].Paused {
		t.Fatalf("person's records %+v, %v", got, err)
	}
	if in := status(t, asst); in.Attention.Assistant.Unseen != 1 {
		t.Fatalf("assistant's status %+v", in.Attention)
	}
}

// TestSuggestTokenProposesButNeverTypes checks suggestions on a solo session: a suggest token proposes input, which
// the session keeps and reports with its own time; text that could press Enter is refused, the token can never type,
// and null withdraws the proposal.
func TestSuggestTokenProposesButNeverTypes(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own, sug := newSecret(t), newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Program: shellProgram(t),
		Lock: lockOf(tok("o", api.RoleOwn, own), tok("s", api.RoleSuggest, sug))})
	if err != nil {
		t.Fatal(err)
	}
	asst := remote(svc, sug).Session(s.ID())
	_, err = asst.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
	wantNeed(t, err, api.RoleOperate)
	_, err = asst.Attach(ctx, api.AttachOptions{Role: api.RoleWriter})
	wantNeed(t, err, api.RoleOperate)
	_, err = asst.Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "rm -rf ~\n"})})
	wantCode(t, err, api.CodeBadRequest)
	in, err := asst.Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{Text: "make test", By: "helper"})})
	if err != nil {
		t.Fatal(err)
	}
	if sg := in.Attention.Assistant.Suggestion; sg == nil || sg.Text != "make test" || sg.By != "helper" || sg.At.IsZero() {
		t.Fatalf("suggestion %+v", sg)
	}
	in, err = local(svc, own).Session(s.ID()).Patch(ctx, api.SessionPatch{Suggestion: api.Some(api.Suggestion{})})
	if err != nil || in.Attention.Assistant.Suggestion != nil {
		t.Fatalf("withdrawn: %+v, %v", in.Attention.Assistant, err)
	}
}

// TestAssistantTokenTypesAsAssistant checks that input with a token marked as an assistant's waits for people even
// when the batch does not say it is an assistant's, while the person's own token types freely.
func TestAssistantTokenTypesAsAssistant(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own, bot := newSecret(t), newSecret(t)
	s, err := local(svc).Start(ctx, api.Spec{Program: shellProgram(t),
		Policy: api.Policy{Assistant: api.AssistantPolicy{Yield: api.YieldTyping, Quiet: api.Duration(5 * time.Minute)}},
		Lock: lockOf(tok("o", api.RoleOwn, own),
			api.TokenSpec{Label: "bot", Role: api.RoleOperate, Secret: bot, Assistant: true})})
	if err != nil {
		t.Fatal(err)
	}
	line := api.Batch{Steps: []api.Step{{Text: "x"}, {Keys: []string{"enter"}}}}
	if _, err := local(svc, own).Session(s.ID()).Input(ctx, line); err != nil {
		t.Fatalf("the person typing: %v", err)
	}
	_, err = remote(svc, bot).Session(s.ID()).Input(ctx, line)
	if e := api.AsError(err); e == nil || e.Guard != "assistant" {
		t.Fatalf("the assistant's token typing right after the person: %v, want guard assistant", err)
	}
	// It cannot type as a person through a writer attach, nor lift a pause.
	_, err = remote(svc, bot).Session(s.ID()).Attach(ctx, api.AttachOptions{Role: api.RoleWriter})
	wantCode(t, err, api.CodeForbidden)
	_, err = remote(svc, bot).Session(s.ID()).Patch(ctx, api.SessionPatch{Paused: api.Some(false)})
	wantCode(t, err, api.CodeForbidden)
}

// TestAssistantInputWaitsForBoxes checks that assistant input waits while a box is shown over the session and goes
// on once the box is gone.
func TestAssistantInputWaitsForBoxes(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	under, err := svc.Start(ctx, api.Spec{Name: "under", Program: shellProgram(t),
		Policy: api.Policy{Assistant: api.AssistantPolicy{Yield: api.YieldOff, Wait: api.Duration(time.Minute)}}})
	if err != nil {
		t.Fatal(err)
	}
	box := bridge(t, svc, api.Spec{Over: &api.OverSpec{Session: "under"}})
	done := make(chan error, 1)
	go func() {
		_, err := under.Input(ctx, api.Batch{Assistant: true, Steps: []api.Step{{Text: "after-box"}, {Keys: []string{"enter"}}}})
		done <- err
	}()
	sessiontest.WaitFor(t, 10*time.Second, "the assistant to wait for the box", func() bool {
		a := status(t, under).Attention.Assistant
		return a.Waiting == 1 && a.Yield == api.AssistWaitBox
	})
	if err := box.Remove(ctx, api.RemoveOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("assistant input after the box went: %v", err)
	}
	waitText(t, under, "GOT:after-box")
}

// TestPauseClosesGroupTopicsToAssistants checks that pausing a group member's assistants closes the group's topics
// to them too, since its displays show the member.
func TestPauseClosesGroupTopicsToAssistants(t *testing.T) {
	svc := newService(t, nil)
	ctx := ctxT(t)
	own, sug, bot := newSecret(t), newSecret(t), newSecret(t)
	if _, err := svc.PutGroup(ctx, "pair", api.GroupSpec{Lock: lockOf(tok("o", api.RoleOwn, own),
		tok("s", api.RoleSuggest, sug),
		api.TokenSpec{Label: "bot", Role: api.RoleOperate, Secret: bot, Assistant: true})}); err != nil {
		t.Fatal(err)
	}
	m, err := local(svc, own).Start(ctx, api.Spec{Group: "pair", Member: "m", Program: shellProgram(t)})
	if err != nil {
		t.Fatal(err)
	}
	st, err := remote(svc, sug).Topics(ctx, "pair", api.TopicOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close(ctx)
	// The keyboard display of a token marked as an assistant's closes too, though taking the keyboard needs control.
	kb := api.TopicOptions{Role: api.TopicDisplay, Keyboard: true}
	bt, err := remote(svc, bot).Topics(ctx, "pair", kb)
	if err != nil {
		t.Fatal(err)
	}
	defer bt.Close(ctx)
	if _, err := local(svc, own).Session(m.ID()).Patch(ctx, api.SessionPatch{Paused: api.Some(true)}); err != nil {
		t.Fatal(err)
	}
	wantRevoked(t, st)
	wantRevoked(t, bt)
	_, err = remote(svc, sug).Topics(ctx, "pair", api.TopicOptions{})
	wantCode(t, err, api.CodePaused)
	_, err = remote(svc, bot).Topics(ctx, "pair", kb)
	wantCode(t, err, api.CodePaused)
}
