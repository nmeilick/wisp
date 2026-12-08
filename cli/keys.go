package cli

import (
	"fmt"
	"strings"

	"github.com/nmeilick/wisp/api"
)

// parseKeys turns vim-style key notation into input steps: <...> names a key (<Enter>, <C-c>, <S-Tab>, <LT> for a
// literal '<'), and everything else is text. Tabs and line breaks in text become the keys that type them. A
// bracketed name of letters, digits, and '-' that is no key fails, so a typo is never typed as text; a '<' that
// starts nothing key-like (as in "a < b") is typed.
func parseKeys(s string) ([]api.Step, error) {
	var steps []api.Step
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			steps = append(steps, api.Step{Text: text.String()})
			text.Reset()
		}
	}
	key := func(k string) {
		flush()
		if n := len(steps); n > 0 && len(steps[n-1].Keys) > 0 {
			steps[n-1].Keys = append(steps[n-1].Keys, k)
			return
		}
		steps = append(steps, api.Step{Keys: []string{k}})
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch c {
		case '\t':
			key("tab")
			i++
			continue
		case '\r', '\n':
			key("enter")
			i++
			continue
		case '<':
			end := strings.IndexByte(s[i+1:], '>')
			// "<->" names the '-' key with modifiers such as <C-->; find the closing bracket after a dash.
			if end == 0 {
				end = -1
			}
			if end > 0 {
				name := s[i+1 : i+1+end]
				if strings.HasSuffix(name, "-") && i+2+end < len(s) && s[i+2+end] == '>' {
					name += ">"
					end++
				}
				if keyLike(name) {
					k, err := keyFromNotation(name)
					if err != nil {
						return nil, err
					}
					if k.literal != "" {
						text.WriteString(k.literal)
					} else {
						key(k.name)
					}
					i += end + 2
					continue
				}
			}
		}
		text.WriteByte(c)
		i++
	}
	flush()
	return steps, nil
}

// keyLike reports text inside brackets that is meant as a key: letters, digits, '-', and one character after a
// modifier dash.
func keyLike(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			// A modifier with a punctuation or non-ASCII key: <C-;>, <A-é>.
			if i := strings.LastIndexByte(name, '-'); i > 0 && i < len(name)-1 {
				return true
			}
			return false
		}
	}
	return true
}

type notationKey struct {
	name    string // the api key string
	literal string // text to type instead (<LT>, <GT>)
}

func keyFromNotation(name string) (notationKey, error) {
	switch strings.ToLower(name) {
	case "lt":
		return notationKey{literal: "<"}, nil
	case "gt":
		return notationKey{literal: ">"}, nil
	}
	k, err := api.ParseKey(name)
	if err != nil {
		return notationKey{}, fmt.Errorf("<%s> is not a key: %v", name, err)
	}
	if k.Name == "" && !k.Ctrl && !k.Alt && !k.Shift && !k.Super {
		// A single character in brackets, such as <a>, is that character typed.
		return notationKey{literal: string(k.Rune)}, nil
	}
	return notationKey{name: k.String()}, nil
}
