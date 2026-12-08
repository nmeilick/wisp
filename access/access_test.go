package access

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

var roles = []api.Role{api.RoleWatch, api.RoleSuggest, api.RoleOperate, api.RoleOwn}

func secret(t *testing.T) string {
	t.Helper()
	s, err := api.NewToken(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// lockWithAllRoles locks o with one token per role and returns the secrets by role.
func lockWithAllRoles(t *testing.T, st *Store, o Object) map[api.Role]string {
	t.Helper()
	secrets := map[api.Role]string{}
	var spec api.LockSpec
	for _, r := range roles {
		secrets[r] = secret(t)
		spec.Tokens = append(spec.Tokens, api.TokenSpec{Label: string(r), Role: r, Secret: secrets[r]})
	}
	if err := st.Lock(o, spec); err != nil {
		t.Fatal(err)
	}
	return secrets
}

func newStore(t *testing.T, o Options) *Store {
	t.Helper()
	st, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// outcome describes a decision as "allow", "unauthorized", "forbidden", or "forbidden need=ROLE".
func outcome(err error) string {
	if err == nil {
		return "allow"
	}
	e := api.AsError(err)
	if e.Need != "" {
		return string(e.Code) + " need=" + string(e.Need)
	}
	return string(e.Code)
}

// expectRole is what a principal holding a token of role r on a locked target gets for a role action, given that
// the principal kind decides the actions no role grants.
func expectRole(a api.Action, r api.Role, ambient bool) string {
	switch a {
	case api.ActionDiscover:
		return "allow"
	case api.ActionSelf:
		return "forbidden"
	case api.ActionDaemonAdmin, api.ActionBreakLock:
		if ambient {
			return "allow"
		}
		return "forbidden"
	}
	need, granted := a.Role()
	if !granted {
		need = api.RoleOwn
		if !ambient {
			return "forbidden"
		}
	}
	if r.Includes(need) {
		return "allow"
	}
	return "forbidden need=" + string(need)
}

func TestRoleMatrixOnLockedSession(t *testing.T) {
	st := newStore(t, Options{})
	az := NewAuthorizer(st, nil)
	id := api.ID("_sLOCKED")
	secrets := lockWithAllRoles(t, st, Session(id))
	target := api.Target{Session: id, Key: "suggest.note"}
	ctx := context.Background()
	for _, kind := range []api.PrincipalKind{api.PrincipalRemote, api.PrincipalLocal} {
		for _, r := range roles {
			p := api.Principal{Kind: kind, Tokens: []string{secrets[r]}}
			for _, a := range api.Actions() {
				got := outcome(az.Authorize(ctx, p, a, target))
				if want := expectRole(a, r, kind == api.PrincipalLocal); got != want {
					t.Errorf("%s with a %s token, %s: got %s, want %s", kind, r, a, got, want)
				}
			}
		}
		// Without a token, or with a wrong one, a locked session is out of reach and its existence is not
		// revealed.
		for _, toks := range [][]string{nil, {secret(t)}} {
			p := api.Principal{Kind: kind, Tokens: toks}
			for _, a := range api.Actions() {
				if _, granted := a.Role(); !granted {
					continue
				}
				if got := outcome(az.Authorize(ctx, p, a, target)); got != "unauthorized" {
					t.Errorf("%s with %d foreign tokens, %s: got %s, want unauthorized", kind, len(toks), a, got)
				}
			}
		}
	}
}

func TestOpenSessionsAndTheDaemonToken(t *testing.T) {
	st := newStore(t, Options{})
	az := NewAuthorizer(st, nil)
	ctx := context.Background()
	open := api.Target{Session: "_sOPEN", Key: "suggest.note"}
	local := api.Principal{Kind: api.PrincipalLocal}
	for _, a := range api.Actions() {
		want := "allow"
		if a == api.ActionSelf {
			want = "forbidden"
		}
		if got := outcome(az.Authorize(ctx, local, a, open)); got != want {
			t.Errorf("local on an open session, %s: got %s, want %s", a, got, want)
		}
		remote := api.Principal{Kind: api.PrincipalRemote}
		want = "unauthorized"
		switch a {
		case api.ActionDiscover:
			want = "allow"
		case api.ActionSelf:
			want = "forbidden"
		}
		if got := outcome(az.Authorize(ctx, remote, a, open)); got != want {
			t.Errorf("remote without a token, %s: got %s, want %s", a, got, want)
		}
	}

	// A daemon token's role is its role on every open session; with own it may also start programs.
	daemon := map[api.Role]string{}
	for _, r := range roles {
		daemon[r] = secret(t)
		if _, err := st.AddToken(Daemon(), api.TokenSpec{Label: string(r), Role: r, Secret: daemon[r]}); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range roles {
		p := api.Principal{Kind: api.PrincipalRemote, Tokens: []string{daemon[r]}}
		for _, a := range api.Actions() {
			want := expectRole(a, r, false)
			if _, granted := a.Role(); !granted && r == api.RoleOwn && a != api.ActionDaemonAdmin &&
				a != api.ActionBreakLock && a != api.ActionSelf {
				want = "allow"
			}
			if got := outcome(az.Authorize(ctx, p, a, open)); got != want {
				t.Errorf("daemon token %s on an open session, %s: got %s, want %s", r, a, got, want)
			}
		}
	}

	// The daemon token never reaches a locked session.
	lockWithAllRoles(t, st, Session("_sLOCKED"))
	p := api.Principal{Kind: api.PrincipalRemote, Tokens: []string{daemon[api.RoleOwn]}}
	if got := outcome(az.Authorize(ctx, p, api.ActionStatus, api.Target{Session: "_sLOCKED"})); got != "unauthorized" {
		t.Errorf("daemon token on a locked session: %s", got)
	}
	// The internal credential has the daemon token's authority.
	p = api.Principal{Kind: api.PrincipalRemote, Tokens: []string{st.InternalCredential()}}
	if got := outcome(az.Authorize(ctx, p, api.ActionSpawn, api.Target{})); got != "allow" {
		t.Errorf("internal credential spawning: %s", got)
	}
}

func TestGroupLockCoversItsSessions(t *testing.T) {
	st := newStore(t, Options{})
	az := NewAuthorizer(st, nil)
	ctx := context.Background()
	secrets := lockWithAllRoles(t, st, Group("dev"))
	member := api.Target{Session: "_sMEMBER", Group: "dev"}
	local := api.Principal{Kind: api.PrincipalLocal}
	if got := outcome(az.Authorize(ctx, local, api.ActionRead, member)); got != "unauthorized" {
		t.Errorf("local without the group's token: %s", got)
	}
	watch := api.Principal{Kind: api.PrincipalRemote, Tokens: []string{secrets[api.RoleWatch]}}
	if got := outcome(az.Authorize(ctx, watch, api.ActionRead, member)); got != "allow" {
		t.Errorf("watch reading a member: %s", got)
	}
	if got := outcome(az.Authorize(ctx, watch, api.ActionInput, member)); got != "forbidden need=operate" {
		t.Errorf("watch typing into a member: %s", got)
	}
	suggest := api.Principal{Kind: api.PrincipalRemote, Tokens: []string{secrets[api.RoleSuggest]}}
	if got := outcome(az.Authorize(ctx, suggest, api.ActionTopic, api.Target{Group: "dev"})); got != "allow" {
		t.Errorf("suggest on the group's topics: %s", got)
	}
	if got := outcome(az.Authorize(ctx, suggest, api.ActionControl, api.Target{Group: "dev"})); got != "forbidden need=operate" {
		t.Errorf("suggest as a controller: %s", got)
	}
}

func TestTokenLifecycleAndExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	st := newStore(t, Options{Now: func() time.Time { return now }})
	o := Session("_sX")
	own := secret(t)
	if err := st.Lock(o, api.LockSpec{Tokens: []api.TokenSpec{{Label: "me", Role: api.RoleOwn, Secret: own}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Lock(o, api.LockSpec{Tokens: []api.TokenSpec{{Label: "me", Role: api.RoleOwn, Secret: own}}}); !errors.Is(err, api.CodeLocked) {
		t.Errorf("locking twice: %v", err)
	}
	if _, err := st.AddToken(Session("_sOPEN"), api.TokenSpec{Label: "x", Role: api.RoleWatch, Secret: own}); !errors.Is(err, api.CodeNotLocked) {
		t.Errorf("adding a token to an open session: %v", err)
	}
	guest := secret(t)
	info, err := st.AddToken(o, api.TokenSpec{Label: "guest", Role: api.RoleWatch, Secret: guest, TTL: api.Duration(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if !info.Expires.Equal(now.Add(time.Hour)) {
		t.Errorf("expires %v", info.Expires)
	}
	if _, err := st.AddToken(o, api.TokenSpec{Label: "guest", Role: api.RoleWatch, Secret: guest}); !errors.Is(err, api.CodeExists) {
		t.Errorf("a label twice: %v", err)
	}
	if next, ok := st.NextExpiry(); !ok || !next.Equal(now.Add(time.Hour)) {
		t.Errorf("next expiry %v %v", next, ok)
	}
	if r, ok := st.Role(o, []string{guest}); !ok || r != api.RoleWatch {
		t.Errorf("guest role %q %v", r, ok)
	}
	now = now.Add(time.Hour)
	if _, ok := st.Role(o, []string{guest}); ok {
		t.Error("an expired token still counts")
	}
	if pruned, err := st.Prune(); err != nil || !pruned {
		t.Errorf("prune: %v %v", pruned, err)
	}
	if got := st.Tokens(o); len(got) != 1 || got[0].Label != "me" {
		t.Errorf("tokens after prune: %v", got)
	}
	if err := st.DeleteToken(o, "me"); !errors.Is(err, api.CodeLastOwner) {
		t.Errorf("deleting the last owner: %v", err)
	}
	if !st.Known(guest) || st.Known(secret(t)) {
		t.Error("an expired and pruned token must stay known, a fresh secret must not")
	}
	if err := st.DeleteToken(o, "nobody"); !errors.Is(err, api.CodeNoToken) {
		t.Errorf("deleting a missing token: %v", err)
	}
	if err := st.Unlock(o); err != nil || st.Locked(o) {
		t.Errorf("unlock: %v, locked %v", err, st.Locked(o))
	}
}

func TestStorePersistsOnlyHashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", FileName)
	st := newStore(t, Options{Path: path})
	secrets := lockWithAllRoles(t, st, Session("_sKEEP"))
	lockWithAllRoles(t, st, Session("_sGONE"))
	daemon := secret(t)
	if _, err := st.AddToken(Daemon(), api.TokenSpec{Label: "d", Role: api.RoleOwn, Secret: daemon}); err != nil {
		t.Fatal(err)
	}
	if err := st.Retain(func(o Object) bool { return o == Session("_sKEEP") }); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append([]string{daemon}, secrets[api.RoleOwn], secrets[api.RoleWatch]) {
		if strings.Contains(string(data), s) {
			t.Fatal("the token file contains a secret")
		}
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("token file mode %v %v", fi.Mode(), err)
		}
	}

	again := newStore(t, Options{Path: path})
	if r, ok := again.Role(Session("_sKEEP"), []string{secrets[api.RoleOperate]}); !ok || r != api.RoleOperate {
		t.Errorf("after reopening: %q %v", r, ok)
	}
	if again.Locked(Session("_sGONE")) {
		t.Error("a dropped lock came back")
	}
	if _, ok := again.Role(Daemon(), []string{daemon}); !ok {
		t.Error("the daemon token did not survive")
	}
	if again.InternalCredential() == st.InternalCredential() {
		t.Error("the internal credential is reused across stores")
	}

	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Options{Path: path}); err == nil {
		t.Error("a damaged token file opened as an empty store")
	}
}

func TestSuggestTokensWriteOnlyAllowedMeta(t *testing.T) {
	st := newStore(t, Options{})
	az := NewAuthorizer(st, nil)
	ctx := context.Background()
	own, suggest, operate := secret(t), secret(t), secret(t)
	spec := api.LockSpec{Tokens: []api.TokenSpec{{Label: "o", Role: api.RoleOwn, Secret: own},
		{Label: "s", Role: api.RoleSuggest, Secret: suggest}, {Label: "op", Role: api.RoleOperate, Secret: operate}}}
	if err := st.Lock(Session("_sDEFAULT"), spec); err != nil {
		t.Fatal(err)
	}
	spec.SuggestMeta = []string{"title", "agent."}
	if err := st.Lock(Session("_sLISTED"), spec); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		session api.ID
		secret  string
		key     string
		want    string
	}{
		{"_sDEFAULT", suggest, "suggest.idea", "allow"},
		{"_sDEFAULT", suggest, "title", "forbidden need=operate"},
		{"_sDEFAULT", operate, "title", "allow"},
		{"_sLISTED", suggest, "title", "allow"},
		{"_sLISTED", suggest, "agent.state", "allow"},
		{"_sLISTED", suggest, "titles", "forbidden need=operate"},
		{"_sLISTED", suggest, "suggest.idea", "forbidden need=operate"},
	} {
		p := api.Principal{Kind: api.PrincipalRemote, Tokens: []string{c.secret}}
		got := outcome(az.Authorize(ctx, p, api.ActionMeta, api.Target{Session: c.session, Key: c.key}))
		if got != c.want {
			t.Errorf("%s key %s: got %s, want %s", c.session, c.key, got, c.want)
		}
	}
	// The allowlist survives in the file.
	path := filepath.Join(t.TempDir(), FileName)
	fst := newStore(t, Options{Path: path})
	if err := fst.Lock(Session("_sLISTED"), spec); err != nil {
		t.Fatal(err)
	}
	if got := newStore(t, Options{Path: path}).SuggestMeta(Session("_sLISTED")); len(got) != 2 {
		t.Errorf("allowlist after reopening: %v", got)
	}
}

func TestHumanChosenTokensNeedWeakTokens(t *testing.T) {
	spec := api.LockSpec{Tokens: []api.TokenSpec{{Label: "o", Role: api.RoleOwn, Secret: "hunter2"}}}
	if err := newStore(t, Options{}).Lock(Session("_sX"), spec); !errors.Is(err, api.CodeBadRequest) {
		t.Errorf("a human-chosen secret: %v", err)
	}
	if _, err := newStore(t, Options{}).AddToken(Daemon(), spec.Tokens[0]); !errors.Is(err, api.CodeBadRequest) {
		t.Errorf("a human-chosen daemon token: %v", err)
	}
	if err := newStore(t, Options{WeakTokens: true}).Lock(Session("_sX"), spec); err != nil {
		t.Errorf("a human-chosen secret with WeakTokens: %v", err)
	}
}
