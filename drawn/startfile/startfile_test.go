package startfile

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

const example = `
# hops
fail     Fatal error

steps jump
    send     ssh jump.example.com
    expect   me@jump:~$

steps become user pw=$SUDO_PW
    send     sudo -iu %{user}
    when     [sudo] password for me:
        secret %{pw}
    expect   %{user}@

start db1 db2 db*
    timeout  20s
    use      jump
    send     ssh %i.internal
    expect(30s) me@%i:~$
    or       "me@%i:~# "
    fail     me@jump:~$
    use      become app $APP_PW
    send     cd /srv/app && git status

start shell
    command  bash -l
    size     100x30

group dev
    script   bar.lua
    allow    type=prompt
    members  shell db1
    later    db*
`

func TestParseAndPlanPutUseParametersAndFailuresTogether(t *testing.T) {
	f := Parse("start", example)
	if p := f.Problems(); len(p) > 0 {
		t.Fatalf("problems: %+v", p)
	}
	p, err := f.Plan("db7")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, s := range p.Steps {
		kinds = append(kinds, string(s.Kind))
	}
	want := []string{"send", "expect", "send", "expect", "send", "expect", "send"}
	if !slices.Equal(kinds, want) {
		t.Fatalf("steps %v, want %v", kinds, want)
	}
	hop := p.Steps[3]
	if hop.Timeout != 30*time.Second || len(hop.Alts) != 2 || hop.Alts[0].Text != "me@db7:~$" ||
		hop.Alts[1].Text != "me@db7:~# " || !hop.AfterInput || hop.Typed != "ssh db7.internal" {
		t.Fatalf("hop check %+v", hop)
	}
	if !slices.ContainsFunc(hop.Fails, func(p Pattern) bool { return p.Text == "me@jump:~$" }) ||
		!slices.ContainsFunc(hop.Fails, func(p Pattern) bool { return p.Text == "Fatal error" }) ||
		!slices.ContainsFunc(hop.Fails, func(p Pattern) bool { return p.Text == "Permission denied" }) {
		t.Fatalf("hop fails %+v", hop.Fails)
	}
	sudo := p.Steps[5]
	if len(sudo.Whens) != 1 || sudo.Whens[0].Answer != StepSecret || sudo.Whens[0].AnswerText != "APP_PW" ||
		p.Steps[1].Timeout != 20*time.Second {
		t.Fatalf("become: %+v, jump timeout %v", sudo, p.Steps[1].Timeout)
	}
	if !slices.Equal(p.Secrets, []string{"APP_PW"}) {
		t.Fatalf("secrets %v", p.Secrets)
	}
	sh, err := f.Plan("shell")
	if err != nil || !slices.Equal(sh.Command, []string{"bash", "-l"}) || sh.Cols != 100 || sh.Rows != 30 {
		t.Fatalf("shell plan %+v, %v", sh, err)
	}
	g, err := f.Group("dev", []string{"sh"}, func(string) (string, error) { return "-- bar", nil })
	if err != nil {
		t.Fatal(err)
	}
	if g.Spec.Policy.Type != "prompt" || len(g.Spec.Members) != 2 || !g.Spec.Members[1].Later ||
		g.Spec.Members[0].Program.Argv[0] != "bash" || len(g.Spec.Extensions) != 1 || g.Spec.Extensions[0].Name != "bar" ||
		!slices.Equal(g.Start, []string{"shell", "db1"}) {
		t.Fatalf("group %+v", g)
	}
	if err := g.Spec.Validate(api.DefaultLimits()); err != nil {
		t.Fatalf("the group spec is invalid: %v", err)
	}
	ids := []string{}
	for _, e := range f.Entries() {
		ids = append(ids, e.ID)
	}
	if !slices.Equal(ids, []string{"db1", "db2", "shell", "dev"}) {
		t.Fatalf("entries %v", ids)
	}
}

func TestParseIsStrict(t *testing.T) {
	for _, c := range []struct{ text, want string }{
		{"start a\n    sned x\n", "unknown keyword 'sned'"},
		{"start a\n    send x\n    command sh\n", "'command' is a setting"},
		{"start a\n    expect (30s) x\n", "after a blank is text"},
		{"start a\n    expect(30s,re) [\n", ""},
		{"start a\n    send \"x\n", "the quote is not closed"},
		{"steps s\n    size 10x10\n", "setting of a start block"},
		{"start a\n    send x\nfail y\n", "goes before the first block"},
		{"group g\n    members nope\n", "no start block for 'nope'"},
		{"start a\n    send x\nstart a\n    send y\n", "already a start id"},
		{"group g\n    allow boxes=none\n    members a\nstart a\n    send x\n", "unknown allow key"},
		{"  send x\n", "must belong to a 'start' or 'steps' block"},
		{"start a\n    ended 300\n", "0 to 255"},
	} {
		f := Parse("f", c.text)
		probs := f.Problems()
		if c.want == "" {
			if _, err := f.Plan("a"); err == nil || !strings.Contains(err.Error(), "invalid regex") {
				t.Errorf("%q: plan error %v, want an invalid regex", c.text, err)
			}
			continue
		}
		if len(probs) == 0 || !strings.Contains(probs[0].Text, c.want) {
			t.Errorf("%q: problems %+v, want %q", c.text, probs, c.want)
		}
	}
	for _, c := range []struct{ text, want string }{
		{"start a\n    secret $PW\n", "must follow the 'expect'"},
		{"start a\n    use a\n", "goes round"},
		{"steps s p\n    send %{p}\nstart a\n    use s\n", "needs a value for its parameter 'p'"},
		{"start a\n    ended\n    send x\n", "must be the last step"},
		{"start a\n    send %{nope}\n", "no parameter"},
		{"start a\n    secret hunter2\n", "never the password itself"},
	} {
		if _, err := Parse("f", c.text).Plan("a"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: plan error %v, want %q", c.text, err, c.want)
		}
	}
}

func TestRunTypesChecksAnswersAndFails(t *testing.T) {
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go svc.Run(context.Background())
	defer svc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := svc.Start(ctx, api.Spec{Transport: api.TransportBridge, Name: "db1"})
	if err != nil {
		t.Fatal(err)
	}
	feed, err := sess.Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A pretend remote host: a hop asks whether to go on, then shows its prompt; sudo fails.
	go func() {
		var line strings.Builder
		for {
			f, err := feed.Recv(context.Background())
			if err != nil {
				return
			}
			in, ok := f.(api.Input)
			if !ok {
				continue
			}
			for _, c := range string(in.Data) {
				if c != '\r' {
					line.WriteRune(c)
					_ = feed.Send(ctx, api.Output{Data: []byte(string(c))})
					continue
				}
				out := "\r\n"
				switch line.String() {
				case "ssh db1.internal":
					out += "continue connecting (yes/no)? "
				case "yes":
					out += "me@db1:~$ "
				case "sudo -i":
					out += "Sorry, try again\r\nme@db1:~$ "
				}
				line.Reset()
				_ = feed.Send(ctx, api.Output{Data: []byte(out)})
			}
		}
	}()
	_ = feed.Send(ctx, api.Output{Data: []byte("me@jump:~$ ")})
	f := Parse("start", `start db1
    send     ssh %i.internal
    when     continue connecting
        send yes
    expect(5s) me@%i:~$
    send     sudo -i
    expect(5s) root@
`)
	p, err := f.Plan("db1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(ctx, svc, p, RunOptions{Session: sess})
	var se *StepError
	if !errors.As(err, &se) || se.Outcome != "failed" || se.Origin.Line != 7 {
		t.Fatalf("run error %v, want the root@ check at line 7 to fail", err)
	}
	if !strings.Contains(se.Screen, "Sorry, try again") || !strings.Contains(se.Screen, "yes") {
		t.Fatalf("screen at the failure:\n%s", se.Screen)
	}
}

func TestKeysLinesTypeTextBetweenKeys(t *testing.T) {
	steps, _, why := splitKeys("ls -la<Enter><C-c>a<b")
	if why != "" || len(steps) != 4 || steps[0].Text != "ls -la" || steps[1].Keys[0] != "Enter" ||
		steps[2].Keys[0] != "C-c" || steps[3].Text != "a<b" {
		t.Fatalf("steps %+v (%s)", steps, why)
	}
	if _, bad, why := splitKeys("<Entr>"); why == "" || bad != "<Entr>" {
		t.Fatalf("a misspelled key was accepted")
	}
}

func TestDurationsPatternsUseAndHopNote(t *testing.T) {
	if p := Parse("f", "start a\n    expect(1m30s) x\n").Problems(); len(p) == 0 || !strings.Contains(p[0].Text, "invalid duration") {
		t.Fatalf("1m30s: %+v", p)
	}
	f := Parse("f", `start web/*
    timeout  90s
    send     ssh jump
    expect   me@jump:~$
    send     ssh db
    expect   me@db:~$
    send     ssh %i
    expect   me@
steps check
    expect   $
    send     uptime
`)
	if p := f.Problems(); len(p) > 0 {
		t.Fatalf("problems %+v", p)
	}
	p, err := f.Plan("web/db/1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Steps[1].Timeout != 90*time.Second || len(p.Notes) != 1 || !strings.Contains(p.Notes[0], "part of the earlier prompt 'me@jump:~$'") {
		t.Fatalf("plan timeout %v, notes %q", p.Steps[1].Timeout, p.Notes)
	}
	u, err := f.PlanUse("check", nil, "web/db/1", 0)
	if err != nil || u.Steps[0].Kind != StepExpect || u.Steps[0].Fails != nil {
		t.Fatalf("use plan %+v, %v", u, err)
	}
	if _, err := Parse("f", "steps s\n    send x\n").PlanUse("s", nil, "a", 0); err == nil ||
		!strings.Contains(err.Error(), "must start with an 'expect'") {
		t.Fatalf("a use without an expect first: %v", err)
	}
}

// TestRunSecretRefusedAfterForeignInput types no password when someone typed into the session after the run's last
// input: the guard refuses the secret step.
func TestRunSecretRefusedAfterForeignInput(t *testing.T) {
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go svc.Run(context.Background())
	defer svc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sess, err := svc.Start(ctx, api.Spec{Transport: api.TransportBridge, Name: "h"})
	if err != nil {
		t.Fatal(err)
	}
	feed, err := sess.Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 16)
	go func() {
		for {
			f, err := feed.Recv(context.Background())
			if err != nil {
				return
			}
			in, ok := f.(api.Input)
			if !ok {
				continue
			}
			got <- string(in.Data)
			if string(in.Data) == "login" {
				// Someone else types before the prompt shows.
				_, _ = sess.Input(ctx, api.Batch{Steps: []api.Step{{Text: "x"}}})
				_ = feed.Send(ctx, api.Output{Data: []byte("\r\nPassword: ")})
			}
		}
	}()
	_ = feed.Send(ctx, api.Output{Data: []byte("$ ")})
	p, err := Parse("start", "start h\n    send login\n    expect(5s) Password:\n    secret $PW\n").Plan("h")
	if err != nil {
		t.Fatal(err)
	}
	_, err = Run(ctx, svc, p, RunOptions{Session: sess,
		Secret: func(context.Context, string) (string, error) { return "hunter2", nil }})
	if e := api.AsError(err); e == nil || e.Class != api.ClassPrecondition {
		t.Fatalf("run error %v, want a refused guard", err)
	}
	for len(got) > 0 {
		if in := <-got; strings.Contains(in, "hunter2") {
			t.Fatalf("the password was typed: %q", in)
		}
	}
}
