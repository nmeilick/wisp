package record

import (
	"strconv"
	"time"
	"unicode/utf8"
)

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string. Terminal output need not be valid UTF-8; every byte that is not part of
// a valid sequence becomes U+FFFD, so the line stays valid JSON for every asciicast reader. Valid non-ASCII text is
// written as is, and only the escapes JSON requires are used.
func appendJSONString(b []byte, s []byte) []byte {
	b = append(b, '"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b = append(b, '\\', '"')
			case '\\':
				b = append(b, '\\', '\\')
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			default:
				if c < 0x20 {
					b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
				} else {
					b = append(b, c)
				}
			}
			i++
			continue
		}
		r, n := utf8.DecodeRune(s[i:])
		if r == utf8.RuneError && n <= 1 {
			b = append(b, `\ufffd`...)
			i++
			continue
		}
		b = append(b, s[i:i+n]...)
		i += n
	}
	return append(b, '"')
}

// incompleteUTF8Tail returns the length of a truncated but so far valid-looking UTF-8 sequence at the end of b, or 0.
func incompleteUTF8Tail(b []byte) int {
	for back := 1; back <= 3 && back <= len(b); back++ {
		c := b[len(b)-back]
		if c&0xC0 == 0x80 {
			continue
		}
		var need int
		switch {
		case c&0xE0 == 0xC0:
			need = 2
		case c&0xF0 == 0xE0:
			need = 3
		case c&0xF8 == 0xF0:
			need = 4
		default:
			return 0
		}
		if need > back {
			return back
		}
		return 0
	}
	return 0
}

// appendSeconds appends d as seconds with six decimals, the asciicast convention.
func appendSeconds(b []byte, d time.Duration) []byte {
	if d < 0 {
		d = 0
	}
	us := (d + 500) / time.Microsecond
	b = strconv.AppendInt(b, int64(us/1e6), 10)
	b = append(b, '.')
	frac := strconv.AppendInt(nil, int64(us%1e6), 10)
	for range 6 - len(frac) {
		b = append(b, '0')
	}
	return append(b, frac...)
}
