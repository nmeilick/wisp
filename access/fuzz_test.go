package access

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
)

func FuzzParseHash(f *testing.F) {
	f.Add(HashSecret("x").String())
	f.Add("ZZ")
	f.Fuzz(func(t *testing.T, s string) {
		h, err := ParseHash(s)
		if err != nil {
			return
		}
		if back, err := ParseHash(h.String()); err != nil || back != h {
			t.Fatalf("%q parsed as %s, which does not parse back (%v)", s, h, err)
		}
	})
}

// FuzzTokenFile opens stores from damaged token files and checks tokens against them.
func FuzzTokenFile(f *testing.F) {
	h := HashSecret("wtk_x").String()
	f.Add([]byte(`{"version":1,"locks":[{"kind":"daemon","tokens":[{"label":"a","role":"own","sha256":"` + h +
		`","created":"2026-01-01T00:00:00Z"}]},{"kind":"session","name":"_saaaaaaaaaaaaaaab","tokens":[{"label":"b","role":"watch","sha256":"` +
		h + `","created":"2026-01-01T00:00:00Z","expires":"2026-01-02T00:00:00Z","assistant":true}],"suggest_meta":["k"]},` +
		`{"kind":"group","name":"g","tokens":[]}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), FileName)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		s, err := Open(Options{Path: path, Now: func() time.Time { return now }})
		if err != nil {
			return
		}
		for _, o := range []Object{Daemon(), Session("_saaaaaaaaaaaaaaab"), Group("g")} {
			s.Role(o, []string{"wtk_x", "y"})
			_ = s.Tokens(o)
			_ = s.SuggestMeta(o)
		}
		s.Check([]string{"wtk_x"})
		s.NextExpiry()
		if _, err := s.Prune(); err != nil {
			t.Fatalf("prune: %v", err)
		}
		if _, err := s.AddToken(Daemon(), api.TokenSpec{Label: "new", Role: api.RoleOwn}); err != nil && api.AsError(err).Code == api.CodeInternal {
			t.Fatalf("adding a token: %v", err)
		}
		if _, err := Open(Options{Path: path}); err != nil {
			t.Fatalf("the store's own file does not open again: %v", err)
		}
	})
}
