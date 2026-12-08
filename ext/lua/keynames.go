package lua

import (
	"strings"
	"unicode"

	"github.com/nmeilick/wisp/api"
)

// parseKey reads a key as extensions write it, in the drawn view's names ("Ctrl-U", "PgUp", "S-Tab", "Esc", "^U", "<C-u>")
// or in the names input batches take ("C-u", "pageup", "escape").
func parseKey(s string) (api.Key, error) {
	t := s
	if len(t) > 2 && strings.HasPrefix(t, "<") && strings.HasSuffix(t, ">") {
		t = t[1 : len(t)-1]
	}
	switch {
	case len(t) == 2 && t[0] == '^':
		t = "C-" + t[1:]
	case len(t) > 5 && strings.EqualFold(t[:5], "ctrl-"):
		t = "C-" + t[5:]
	}
	return api.ParseKey(t)
}

// viewName is the name the drawn view gives a named key without modifiers.
func viewName(name string) string {
	switch name {
	case "escape":
		return "Esc"
	case "pageup":
		return "PgUp"
	case "pagedown":
		return "PgDn"
	}
	return strings.ToUpper(name[:1]) + name[1:] // enter -> Enter, f5 -> F5
}

// keyName is the canonical name of a key, the one bindings are stored and looked up by: the view's name where it has
// one ("Ctrl-U", "PgUp", "S-Tab", "F5", "q"), else the input batch notation ("M-x", "C-S-up").
func keyName(k api.Key) string {
	plain := !k.Ctrl && !k.Alt && !k.Shift && !k.Super
	switch {
	case plain && k.Name != "":
		return viewName(k.Name)
	case plain:
		return string(k.Rune)
	case k.Shift && !k.Ctrl && !k.Alt && !k.Super && k.Name == "tab":
		return "S-Tab"
	case k.Ctrl && !k.Alt && !k.Shift && !k.Super && k.Name == "" && ctrlRune(k.Rune):
		return "Ctrl-" + string(unicode.ToUpper(k.Rune))
	}
	return keyString(k)
}

// ctrlRune reports whether Ctrl with r is a control key a terminal sends: a letter or one of @[\]^_.
func ctrlRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || strings.ContainsRune(`@[\]^_`, r)
}
