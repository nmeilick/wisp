package netserve

import (
	"os"
	"path/filepath"
	"testing"
)

// FuzzPasswordFile reads damaged password files; every hash a file is accepted with must parse.
func FuzzPasswordFile(f *testing.F) {
	f.Add([]byte("# users\nalice:$2a$04$abcdefghijklmnopqrstuuJ8Hn6Lw2gWXN7uC0hp3bVQK/PjYk6aW\n" +
		"bob:$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5\n\n"))
	f.Add([]byte("x:$argon2id$v=19$m=1,t=1,p=1,m=2$AAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA\r\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "passwords")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		users, err := readPasswords(path)
		if err != nil {
			return
		}
		for user, h := range users {
			if user == "" {
				t.Fatal("an empty user name was accepted")
			}
			ph, err := parseHash(h)
			if err != nil {
				t.Fatalf("user %q has a hash that does not parse: %v", user, err)
			}
			if a := ph.argon; !ph.bcrypt && (a.memory > maxArgonMemory || a.time > maxArgonTime || a.threads > maxArgonThreads) {
				t.Fatalf("user %q has a hash beyond the cost limits: %+v", user, a)
			}
		}
	})
}
