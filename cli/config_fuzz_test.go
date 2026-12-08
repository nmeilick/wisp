package cli

import "testing"

// FuzzConfig parses damaged config files: a bad file fails with an error, never a panic.
func FuzzConfig(f *testing.F) {
	f.Add([]byte(`[run]
size = "100x30"
scrollback = "10MB"
detached_idle = "1h"
max_lifetime = "2d"

[attach]
key = "C-q"
on_slow = "resync"
history = 1000

[alerts]
done = "Build finished"
err = { match = "error|fail", regex = true, icase = true }

[png]
fonts = ["a.bdf"]
`))
	f.Add([]byte("[alerts.x]\nmatch = '(?i)a{1000}{1000}'\nregex = true\n[[run]]\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		var c fileConfig
		_ = c.parse(data)
	})
}
