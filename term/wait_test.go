package term

import (
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func TestWaitText(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("Password: ")
	cases := []struct {
		c    api.Condition
		want api.Outcome
	}{
		{api.Condition{Text: "Password:"}, api.OutcomeMet},
		{api.Condition{Text: "password:", ICase: true}, api.OutcomeMet},
		{api.Condition{Regex: `^Pass\w+:$`}, api.OutcomeMet},
		{api.Condition{Text: "nope"}, ""},
		{api.Condition{Text: "Password:", Since: f.Seq()}, ""},
	}
	for i, tc := range cases {
		if got := check(f.wait(untilAny(tc.c))); got != tc.want {
			t.Errorf("case %d: %q, want %q", i, got, tc.want)
		}
	}
	// Text matches across a soft wrap.
	f.write("\r\n" + "0123456789012345678" + "9abc")
	if check(f.wait(untilAny(api.Condition{Text: "89abc"}))) != api.OutcomeMet {
		t.Fatal("wrapped line not matched")
	}
}

func TestWaitTextWithAPromptsTrailingSpace(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("$ ")
	if check(f.wait(untilAny(api.Condition{Text: "$ "}))) != api.OutcomeMet {
		t.Fatal("'$ ' does not match a bare prompt")
	}
	if check(f.wait(untilAny(api.Condition{Text: "$ ", Gone: true}))) != "" {
		t.Fatal("--gone '$ ' met while the prompt shows")
	}
	// A space the program never wrote is not part of the line.
	before := f.Seq()
	f.write("\r\n$\x1b[2C")
	if check(f.wait(untilAny(api.Condition{Regex: `^\$ +$`, Since: before}))) != "" {
		t.Fatal("cells the program skipped count as spaces")
	}
}

func TestWaitTextScrolledIntoHistory(t *testing.T) {
	f := newFixture(t, 20, 3)
	w := f.wait(untilAny(api.Condition{Text: "DONE"}))
	f.write("DONE\r\n1\r\n2\r\n3\r\n4")
	if check(w) != api.OutcomeMet {
		t.Fatal("text that scrolled away during the wait was missed")
	}
}

func TestWaitAfterInputAndTyped(t *testing.T) {
	f := newFixture(t, 30, 5)
	f.write("ok\r\n$ ")
	n := f.Input("", false)
	f.write("echo ok")
	// The echo of what was typed does not count; the program's own output does.
	w := f.wait(untilAny(api.Condition{Text: "ok", AfterInput: api.InputRef{Seq: n}, Typed: "echo ok"}))
	if check(w) != "" {
		t.Fatal("echo counted as output")
	}
	f.write("\r\nok\r\n$ ")
	if check(w) != api.OutcomeMet {
		t.Fatal("output after the input not seen")
	}
	// Text that was on the screen at the input is not new.
	w = f.wait(untilAny(api.Condition{Text: "$", AfterInput: api.LatestInput()}))
	if check(w) != api.OutcomeMet {
		t.Fatal("the prompt printed after the input is new")
	}
	n = f.Input("", false)
	if check(f.wait(untilAny(api.Condition{Text: "ok", AfterInput: api.InputRef{Seq: n}}))) != "" {
		t.Fatal("old text counted after the input")
	}
}

func TestWaitGoneChangedIdleSettled(t *testing.T) {
	f := newFixture(t, 20, 4)
	f.write("Loading...")
	gone := f.wait(untilAny(api.Condition{Text: "Loading", Gone: true}))
	changed := f.wait(untilAny(api.Condition{Changed: true}))
	idle := f.wait(untilAny(api.Condition{Idle: ms(500)}))
	settled := f.wait(untilAny(api.Condition{Settled: ms(200)}))
	if check(gone) != "" || check(changed) != "" || check(idle) != "" || check(settled) != "" {
		t.Fatal("held too early")
	}
	f.clock.add(300 * time.Millisecond)
	if check(settled) != "" {
		t.Fatal("settled without a change")
	}
	f.write("\r\x1b[KReady")
	if check(gone) != api.OutcomeMet || check(changed) != api.OutcomeMet {
		t.Fatal("gone or changed missed")
	}
	if d := settled.Deadline(); !d.Equal(f.clock.now().Add(200 * time.Millisecond)) {
		t.Fatalf("settled deadline %v", d)
	}
	f.clock.add(200 * time.Millisecond)
	if check(settled) != api.OutcomeMet {
		t.Fatal("settled missed")
	}
	if check(idle) != "" {
		t.Fatal("idle held though the text changed 200 ms ago")
	}
	f.clock.add(300 * time.Millisecond)
	if check(idle) != api.OutcomeMet {
		t.Fatal("idle missed")
	}
}

func TestWaitStateConditions(t *testing.T) {
	f := newFixture(t, 20, 4)
	seq := f.Seq()
	hidden := f.wait(untilAny(api.Condition{HiddenInput: true, Since: seq}))
	fg := f.wait(untilAny(api.Condition{Foreground: "vim"}))
	f.SetHiddenInput(ptr(true))
	f.SetForeground(&api.Foreground{Pgid: 7, Name: "vim"})
	if check(hidden) != api.OutcomeMet || check(fg) != api.OutcomeMet {
		t.Fatal("hidden input or foreground missed")
	}
	if check(f.wait(untilAny(api.Condition{HiddenInput: true, Since: f.Seq()}))) != "" {
		t.Fatal("hidden input that began before since counted")
	}
	if h := f.Mode().HiddenInput; h == nil || !*h || f.Info().Terminal.HiddenInput == nil {
		t.Fatal("hidden input not reported")
	}
}

func TestWaitOutcomes(t *testing.T) {
	f := newFixture(t, 20, 4)
	w := f.wait(api.Until{Any: []api.Condition{{Text: "never"}, {Regex: "err(or)?", Fail: true}}, Timeout: ms(1000),
		View: &api.ViewSpec{}})
	f.write("an error")
	r, done := w.Check()
	if !done || r.Outcome != api.OutcomeFailed || r.Met == nil || *r.Met != 1 || r.Screen == nil || r.Screen.Text != "an error" {
		t.Fatalf("fail: %+v", r)
	}
	w = f.wait(api.Until{Any: []api.Condition{{Text: "never"}}, Timeout: ms(1000)})
	if d := w.Deadline(); !d.Equal(f.clock.now().Add(time.Second)) {
		t.Fatalf("deadline %v", d)
	}
	f.clock.add(time.Second)
	if check(w) != api.OutcomeTimeout {
		t.Fatal("timeout missed")
	}
	all := f.wait(untilAny(api.Condition{All: []api.Condition{{Text: "error"}, {Ended: true}}}))
	never := f.wait(untilAny(api.Condition{Text: "never"}))
	f.SetEnded()
	if check(all) != api.OutcomeMet || check(never) != api.OutcomeEnded {
		t.Fatal("ended outcomes wrong")
	}
}

func TestWaitPromptAndCommandSince(t *testing.T) {
	f := newFixture(t, 30, 5)
	f.write(bashCommand("make", "built\r\n", "0"))
	seq := f.Seq()
	prompt := f.wait(untilAny(api.Condition{Prompt: true, Since: seq}))
	ended := f.wait(untilAny(api.Condition{CommandEnded: true, Since: seq}))
	if check(prompt) != "" || check(ended) != "" {
		t.Fatal("old prompt or command counted after since")
	}
	f.write(bashCommand("make test", "FAIL\r\n", "1"))
	r, _ := ended.Check()
	if r.Outcome != api.OutcomeMet || r.Command == nil || r.Command.Line != "make test" || *r.Command.Exit != 1 {
		t.Fatalf("command: %+v", r)
	}
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07")
	if check(prompt) != api.OutcomeMet {
		t.Fatal("prompt missed")
	}
}
