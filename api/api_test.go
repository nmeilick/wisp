package api

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestDecodeStrict(t *testing.T) {
	for _, tc := range []struct {
		body, field string
	}{
		{`{"steps":[{"text":"a"},{"keys":["enter"],"bogus":1}]}`, "steps[1].bogus"},
		{`{"steps":[{"sleep_ms":1.5}]}`, "steps[0].sleep_ms"},
		{`{"steps":[],"steps":[]}`, "steps"},
		{`{"steps":[{"text":"a"}]} x`, ""},
	} {
		var b Batch
		err := Decode([]byte(tc.body), &b)
		e := AsError(err)
		if e == nil || e.Code != CodeBadRequest || e.Field != tc.field {
			t.Errorf("%s: got %v, want bad_request at %q", tc.body, err, tc.field)
		}
	}
}

func TestJSONRoundTrip(t *testing.T) {
	seq := uint64(0)
	in := Spec{
		Name:    "build",
		Program: Program{Argv: []string{"make", "-j8"}},
		Colors:  &Colors{Fg: RGB(0xdc, 0xd7, 0xba), Bg: RGB(0x1f, 0x1f, 0x28)},
		Alerts:  []Alert{{Name: "err", When: Condition{Regex: `error|fail`, ICase: true}}},
		Limits:  SessionLimits{Idle: Duration(90 * time.Second)},
	}
	data, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"name":"build","program":{"argv":["make","-j8"]},"colors":{"fg":"#dcd7ba","bg":"#1f1f28"},` +
		`"alerts":[{"name":"err","when":{"regex":"error|fail","icase":true}}],"limits":{"idle_ms":90000}}`
	if string(data) != want {
		t.Fatalf("encoding:\n got %s\nwant %s", data, want)
	}
	var back Spec
	if err := Decode(data, &back); err != nil {
		t.Fatal(err)
	}
	if again, _ := Encode(back); !bytes.Equal(again, data) {
		t.Errorf("round trip changed the spec: %s", again)
	}
	if err := back.Validate(DefaultLimits()); err != nil {
		t.Errorf("valid spec rejected: %v", err)
	}

	var p SessionPatch
	if err := Decode([]byte(`{"name":null,"meta":{"a":null,"b":"c"}}`), &p); err != nil {
		t.Fatal(err)
	}
	if !p.Name.Set || p.Name.Value != "" || p.Attention.Set || p.Meta["a"] != nil || *p.Meta["b"] != "c" {
		t.Errorf("merge patch decoded wrong: %+v", p)
	}

	var r Require
	if err := Decode([]byte(`{"input_seq":0}`), &r); err != nil || r.InputSeq == nil || *r.InputSeq != seq {
		t.Errorf("input_seq 0 must stay distinct from absent: %+v %v", r, err)
	}
}

func TestSpecValidate(t *testing.T) {
	l := DefaultLimits()
	ok := Spec{Program: Program{Argv: []string{"sh"}}}
	for _, tc := range []struct {
		name  string
		edit  func(*Spec)
		field string
	}{
		{"no program", func(s *Spec) { s.Program.Argv = nil }, "program.argv"},
		{"too wide", func(s *Spec) { s.Cols = 1001 }, "cols"},
		{"bad name", func(s *Spec) { s.Name = "42" }, "name"},
		{"member without group", func(s *Spec) { s.Member = "db" }, "member"},
		{"bad alert regex", func(s *Spec) { s.Alerts = []Alert{{Name: "x", When: Condition{Regex: "("}}} }, "alerts[0].when.regex"},
		{"alert with since", func(s *Spec) { s.Alerts = []Alert{{Name: "x", When: Condition{Text: "a", Since: 3}}} }, "alerts[0].when"},
		{"lock without owner", func(s *Spec) {
			s.Lock = &LockSpec{Tokens: []TokenSpec{{Label: "a", Role: RoleWatch, Secret: "secret"}}}
		}, "lock.tokens"},
		{"malformed generated token", func(s *Spec) {
			s.Lock = &LockSpec{Tokens: []TokenSpec{{Label: "a", Role: RoleOwn, Secret: TokenPrefix + "abc"}}}
		}, "lock.tokens[0].secret"},
		{"bad env", func(s *Spec) { s.Program.Env = []string{"NOEQUALS"} }, "program.env[0]"},
		{"lifetime over limit", func(s *Spec) { s.Limits.Lifetime = l.MaxLifetime + 1 }, "limits.lifetime_ms"},
	} {
		s := ok
		tc.edit(&s)
		e := AsError(s.Validate(l))
		if e == nil || e.Field != tc.field {
			t.Errorf("%s: got %v, want an error at %q", tc.name, e, tc.field)
		}
	}
}

func TestUntilValidate(t *testing.T) {
	l := DefaultLimits()
	yes := true
	valid := []Condition{
		{Text: "$ "},
		{Regex: `^done \d+$`, ICase: true},
		{Text: "Loading", Gone: true},
		{Changed: true, AfterInput: LatestInput()},
		{Settled: Duration(200 * time.Millisecond), AfterInput: InputRef{Seq: 4}, PastInputLine: true},
		{Text: "ls", AfterInput: LatestInput(), Typed: "ls"},
		{AltScreen: &yes},
		{Alert: "*", AfterHit: 3},
		{All: []Condition{{Prompt: true, Since: 10}, {Foreground: "bash"}}, Fail: true},
	}
	if err := (Until{Any: valid}).Validate(l); err != nil {
		t.Fatalf("valid conditions rejected: %v", err)
	}
	for _, tc := range []struct {
		c     Condition
		field string
	}{
		{Condition{}, "any[0]"},
		{Condition{Text: "a", Prompt: true}, "any[0]"},
		{Condition{Regex: "a(b"}, "any[0].regex"},
		{Condition{Text: "a\nb"}, "any[0].text"},
		{Condition{Text: "a", Regex: "b"}, "any[0].regex"},
		{Condition{Text: "a", Since: 1, AfterInput: LatestInput()}, "any[0].after_input"},
		{Condition{Text: "a", Gone: true, Since: 2}, "any[0]"},
		{Condition{Text: "a", Typed: "a"}, "any[0].typed"},
		{Condition{Idle: 5, PastInputLine: true}, "any[0].past_input_line"},
		{Condition{All: []Condition{{All: []Condition{{Ended: true}}}}}, "any[0].all[0].all"},
		{Condition{All: []Condition{{Ended: true, Fail: true}}}, "any[0].all[0].fail"},
		{Condition{All: []Condition{{Ended: true}}, Text: "x"}, "any[0]"},
		{Condition{Foreground: "a\x01"}, "any[0].foreground"},
		{Condition{Alert: "bad name!"}, "any[0].alert"},
	} {
		e := AsError(Until{Any: []Condition{tc.c}}.Validate(l))
		if e == nil || e.Field != tc.field {
			t.Errorf("%+v: got %v, want an error at %q", tc.c, e, tc.field)
		}
	}
	if e := AsError((Until{Any: valid, Timeout: l.MaxWait + 1}).Validate(l)); e == nil || e.Field != "timeout_ms" {
		t.Errorf("timeout over the limit: %v", e)
	}
}

func TestParseKey(t *testing.T) {
	for in, want := range map[string]string{
		"Enter": "enter", "RETURN": "enter", "C-c": "C-c", "C-C": "C-c", "C-S-c": "C-S-c", "M-x": "M-x",
		"A-S-Up": "M-S-up", "f12": "f12", "-": "-", "C--": "C--", "é": "é", "D-a": "D-a",
	} {
		k, err := ParseKey(in)
		if err != nil || k.String() != want {
			t.Errorf("ParseKey(%q) = %v, %v; want %s", in, k, err, want)
		}
	}
	for _, in := range []string{"", "C-", "C-C-a", "ab", "f26", "f0", "<C-c>", "\t"} {
		if _, err := ParseKey(in); err == nil {
			t.Errorf("ParseKey(%q) succeeded", in)
		}
	}
}

func TestBatchValidate(t *testing.T) {
	l := DefaultLimits()
	ok := Batch{Steps: []Step{{Text: "ls"}, {Keys: []string{"enter"}}, {Sleep: Duration(time.Second)}}}
	if err := ok.Validate(l); err != nil {
		t.Fatalf("valid batch rejected: %v", err)
	}
	for _, tc := range []struct {
		b     Batch
		field string
	}{
		{Batch{}, "steps"},
		{Batch{Steps: []Step{{Text: "a", Paste: "b"}}}, "steps[0]"},
		{Batch{Steps: []Step{{Keys: []string{"nope"}}}}, "steps[0].keys[0]"},
		{Batch{Steps: []Step{{Sleep: Duration(time.Second)}, {Sleep: Duration(time.Second)}, {Sleep: 1}}}, "steps"},
		{Batch{Steps: []Step{{Mouse: &MouseStep{Button: MouseLeft}}}}, "steps[0].mouse"},
		{Batch{Steps: []Step{{Text: "a"}}, Require: Require{Prompt: 3}}, "require.prompt"},
		{Batch{Steps: []Step{{Paste: "a\nb"}}, Require: Require{Prompt: 3}}, "steps[0].paste"},
	} {
		e := AsError(tc.b.Validate(l))
		if e == nil || e.Field != tc.field {
			t.Errorf("%+v: got %v, want an error at %q", tc.b, e, tc.field)
		}
	}
}

func TestIDsAndRefs(t *testing.T) {
	id, err := NewID(KindSession, strings.NewReader("0123456789"))
	if err != nil || !id.Valid(KindSession) || id.Valid(KindClient) || len(id) != 18 {
		t.Fatalf("NewID = %q, %v", id, err)
	}
	for in, kind := range map[string]RefKind{string(id): RefID, "12": RefNumber, "build": RefName, "dev/db": RefName} {
		r, err := ParseRef(in)
		if err != nil || r.Kind != kind || r.String() != in {
			t.Errorf("ParseRef(%q) = %+v, %v", in, r, err)
		}
	}
	for _, in := range []string{"", "0", "012", "_sshort", "_x" + string(id[2:]), "a/b/c", "-x", "dev/"} {
		if _, err := ParseRef(in); err == nil {
			t.Errorf("ParseRef(%q) succeeded", in)
		}
	}
	tok, err := NewToken(nil)
	if err != nil || CheckToken(tok) != nil || CheckToken(tok+"a") == nil {
		t.Errorf("token %q does not check out: %v", tok, err)
	}
}

func TestPrincipalHidesTokens(t *testing.T) {
	p := Principal{Kind: PrincipalRemote, ID: "peer", Tokens: []string{"s3cret"}}
	for _, s := range []string{p.String(), strings.TrimSpace(fmt.Sprintf("%v %+v %#v %s", p, p, p, p)), p.LogValue().String()} {
		if strings.Contains(s, "s3cret") {
			t.Errorf("principal formatting leaks a token: %s", s)
		}
	}
	if !RoleOwn.Includes(RoleOperate) || RoleSuggest.Includes(RoleOperate) || Role("x").Includes(RoleWatch) {
		t.Error("role order is wrong")
	}
	for _, a := range Actions() {
		if _, granted := a.Role(); !granted && a != ActionDiscover && a != ActionDaemonRead && a != ActionDaemonAdmin &&
			a != ActionSpawn && a != ActionRecordFile && a != ActionGroupDefine && a != ActionBreakLock && a != ActionSelf {
			t.Errorf("action %s is granted by no role", a)
		}
	}
}

func TestErrorClasses(t *testing.T) {
	if s := Errorf(CodeGuard, "x").HTTPStatus(); s != 412 {
		t.Errorf("guard status %d", s)
	}
	if s := Code("from_the_future").Class().HTTPStatus(); s != 500 {
		t.Errorf("unknown code status %d", s)
	}
}

func TestReviewRegressions(t *testing.T) {
	l := DefaultLimits()
	if _, _, err := EncodeFrame(&Input{Data: []byte("ls\r")}); err == nil {
		t.Error("a pointer to a binary frame must not encode as JSON text")
	}
	region := ViewSpec{Region: &Region{Row: int(^uint(0) >> 1), Col: 1, Rows: 2, Cols: 1}}
	if region.Validate(l) == nil {
		t.Error("an overflowing region passed")
	}
	if (Spec{Group: "g", Name: "x", Program: Program{Argv: []string{"sh"}}}).Validate(l) == nil {
		t.Error("a group session without a member passed")
	}
	if ValidateFrame(StreamAttach, Output{Data: []byte("x")}, l) == nil || ValidateFrame(StreamAttach, Push{Topic: "t"}, l) == nil {
		t.Error("frames from other streams passed on an attach stream")
	}
	if err := ValidateFrame(StreamFeed, Output{Data: []byte("x")}, l); err != nil {
		t.Errorf("bridge output rejected on a feed: %v", err)
	}
}

func TestHostCommitments(t *testing.T) {
	l := DefaultLimits()
	err := error(Errorf(CodeSessionLimit, "too many"))
	if !errors.Is(err, CodeSessionLimit) || !errors.Is(err, ClassLimit) || errors.Is(err, ClassConflict) {
		t.Error("codes and classes must work as sentinel errors")
	}
	if e := AsError(SelfPatch{Meta: map[string]*string{"role": nil}}.Validate([]string{"host"}, l)); e == nil || e.Code != CodeForbidden {
		t.Errorf("self patch outside the allowlist: %v", e)
	}
	if (Spec{Program: Program{Argv: []string{"sh"}}, Limits: SessionLimits{Idle: Duration(30 * 24 * time.Hour)}}).Validate(l) != nil {
		t.Error("idle limits of 30 days must be accepted")
	}
	if (Spec{Program: Program{Argv: []string{"sh"}}, Policy: Policy{Clipboard: "maybe"}}).Validate(l) == nil {
		t.Error("an unknown clipboard policy passed")
	}
	for _, e := range EndedBys() {
		if !e.Valid() {
			t.Errorf("end cause %q is not valid", e)
		}
	}
}

// A bad value under an object member whose name is a number is reported at that member, not as an array index.
func TestDecodeFieldOfNumericMember(t *testing.T) {
	var s Spec
	if e := AsError(Decode([]byte(`{"meta":{"0":5}}`), &s)); e == nil || e.Field != "meta.0" {
		t.Fatalf("got %v, want bad_request at meta.0", e)
	}
}

func TestRecordPolicyKeepsItsFloor(t *testing.T) {
	key := SealKeyPrefix + strings.Repeat("A", 43)
	other := SealKeyPrefix + strings.Repeat("B", 43)
	p := RecordPolicy{SealKey: key, Input: true}
	got, err := p.Apply(RecordingSpec{})
	if err != nil || got.Secrets != SecretsSeal || got.SealKey != key || !got.Input {
		t.Fatalf("filled in: %+v, %v", got, err)
	}
	for _, spec := range []RecordingSpec{{Passwords: true}, {Secrets: SecretsMark}, {SealKey: other}, {SecretPrompt: "^$"}} {
		if _, err := p.Apply(spec); AsError(err) == nil || AsError(err).Code != CodeForbidden {
			t.Fatalf("%+v: %v, want forbidden", spec, err)
		}
	}
	if _, err := (RecordPolicy{Secrets: SecretsMark}).Apply(RecordingSpec{Secrets: SecretsDrop}); AsError(err) == nil {
		t.Fatal("drop passed a mark floor")
	}
	if got, err := (RecordPolicy{Secrets: SecretsMark}).Apply(RecordingSpec{SealKey: other}); err != nil || got.Secrets != SecretsSeal {
		t.Fatalf("a stronger mode: %+v, %v", got, err)
	}
}

// TestRecordPolicyCeilingAllowsOnlyListedModes checks that a policy allowing only drop gives specs without a mode
// drop and refuses mark, seal, and passwords, while a floor and a ceiling together keep both rules.
func TestRecordPolicyCeilingAllowsOnlyListedModes(t *testing.T) {
	key := SealKeyPrefix + strings.Repeat("A", 43)
	p := RecordPolicy{AllowSecrets: []SecretMode{SecretsDrop}}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if got, err := p.Apply(RecordingSpec{Input: true}); err != nil || got.Secrets != SecretsDrop {
		t.Fatalf("filled in: %+v, %v", got, err)
	}
	for _, spec := range []RecordingSpec{{Secrets: SecretsMark}, {SealKey: key}, {Passwords: true}, {SecretPrompt: "^$"}} {
		if _, err := p.Apply(spec); AsError(err) == nil || AsError(err).Code != CodeForbidden {
			t.Fatalf("%+v: %v, want forbidden", spec, err)
		}
	}
	both := RecordPolicy{Secrets: SecretsMark, AllowSecrets: []SecretMode{SecretsDrop, SecretsSeal}}
	if got, err := both.Apply(RecordingSpec{SealKey: key}); err != nil || got.Secrets != SecretsSeal {
		t.Fatalf("an allowed mode above the floor: %+v, %v", got, err)
	}
	if _, err := both.Apply(RecordingSpec{Secrets: SecretsDrop}); AsError(err) == nil || AsError(err).Code != CodeForbidden {
		t.Fatalf("drop passed a mark floor: %v", err)
	}
	if err := (RecordPolicy{Secrets: SecretsSeal, SealKey: key, AllowSecrets: []SecretMode{SecretsDrop}}).Validate(); err == nil {
		t.Fatal("a ceiling below the floor validated")
	}
}

// TestSpecMemoryCapBounds checks the bounds of a session's engine memory cap.
func TestSpecMemoryCapBounds(t *testing.T) {
	l := DefaultLimits()
	spec := Spec{Program: Program{Argv: []string{"sh"}}}
	for _, c := range []struct {
		mem int64
		ok  bool
	}{{0, true}, {MinMemoryCap, true}, {MaxMemoryCap, true}, {MinMemoryCap - 1, false}, {MaxMemoryCap + 1, false}} {
		spec.Limits.Memory = c.mem
		if err := spec.Validate(l); (err == nil) != c.ok {
			t.Errorf("memory %d: %v", c.mem, err)
		}
	}
}

// Raise holds a session's policy to an adopting server's: the stronger floor, the modes both ceilings allow, and
// the adopting server's rules where the two cannot both hold.
func TestRecordPolicyRaise(t *testing.T) {
	for _, c := range []struct {
		name string
		p, q RecordPolicy
		want RecordPolicy
	}{
		{"ceiling only on the server", RecordPolicy{Input: true}, RecordPolicy{AllowSecrets: []SecretMode{SecretsDrop}},
			RecordPolicy{Input: true, AllowSecrets: []SecretMode{SecretsDrop}}},
		{"both ceilings narrow", RecordPolicy{AllowSecrets: []SecretMode{SecretsMark, SecretsDrop}},
			RecordPolicy{Secrets: SecretsMark, AllowSecrets: []SecretMode{SecretsSeal, SecretsMark}},
			RecordPolicy{Secrets: SecretsMark, AllowSecrets: []SecretMode{SecretsMark}}},
		{"conflict: the server wins", RecordPolicy{Secrets: SecretsMark, Input: true},
			RecordPolicy{AllowSecrets: []SecretMode{SecretsDrop}},
			RecordPolicy{Input: true, AllowSecrets: []SecretMode{SecretsDrop}}},
		{"floor rises", RecordPolicy{Secrets: SecretsDrop}, RecordPolicy{Secrets: SecretsMark},
			RecordPolicy{Secrets: SecretsMark}},
	} {
		got := c.p.Raise(c.q)
		if !got.Equal(c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
		if again := got.Raise(c.q); !again.Equal(got) {
			t.Errorf("%s: raising again changed %+v to %+v", c.name, got, again)
		}
	}
}

// A raise that would leave only seal without a key, where the adopting server alone needs none, takes its rules.
func TestRecordPolicyRaiseKeepsRecordingsPossible(t *testing.T) {
	q := RecordPolicy{AllowSecrets: []SecretMode{SecretsDrop, SecretsSeal}}
	got := RecordPolicy{Secrets: SecretsMark}.Raise(q)
	if !got.Equal(q) {
		t.Fatalf("raised to %+v, want %+v", got, q)
	}
	if _, err := got.Apply(RecordingSpec{}); err != nil {
		t.Fatalf("a recording under the raised policy: %v", err)
	}
}
