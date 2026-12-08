package vt

import "github.com/nmeilick/wisp/vt/internal/engine"

// CodepointWidth returns the width of r in cells (0, 1, or 2) by the same
// table the terminal uses when printing. Summing it over a string predicts
// layout only while grapheme clustering (mode 2027) is off.
func (t *Terminal) CodepointWidth(r rune) int {
	w := 0
	_ = t.in.Do(func(m *engine.Module) error {
		w = int(m.Xghostty_unicode_codepoint_width(int32(r)) & 0xff)
		return nil
	})
	return w
}

// GraphemeWidth measures the first grapheme cluster of cps with the rules the
// terminal uses under grapheme clustering (mode 2027). It returns the number
// of codepoints in the cluster and its width in cells; n is 0 only for empty
// input.
func (t *Terminal) GraphemeWidth(cps []rune) (n, width int) {
	_ = t.in.Do(func(m *engine.Module) error {
		var err error
		n, width, err = t.graphemeWidth(m, cps)
		return err
	})
	return n, width
}

// StringWidth returns the width of s in cells under grapheme clustering
// (mode 2027), the terminal's recommended setting.
func (t *Terminal) StringWidth(s string) int {
	cps := []rune(s)
	total := 0
	_ = t.in.Do(func(m *engine.Module) error {
		p, err := t.putRunes(cps)
		if err != nil {
			return err
		}
		out := p + 4*int32(len(cps))
		for i := 0; i < len(cps); {
			n := int(m.Xghostty_unicode_grapheme_width(p+4*int32(i), int32(len(cps)-i), out))
			if n <= 0 {
				break
			}
			total += int(t.in.U8(out))
			i += n
		}
		return nil
	})
	return total
}

func (t *Terminal) graphemeWidth(m *engine.Module, cps []rune) (int, int, error) {
	if len(cps) == 0 {
		return 0, 0, nil
	}
	p, err := t.putRunes(cps)
	if err != nil {
		return 0, 0, err
	}
	out := p + 4*int32(len(cps))
	n := int(m.Xghostty_unicode_grapheme_width(p, int32(len(cps)), out))
	return n, int(t.in.U8(out)), nil
}

// putRunes copies cps into scratch memory as uint32 values, followed by four
// spare bytes for an output value.
func (t *Terminal) putRunes(cps []rune) (int32, error) {
	p, err := t.in.AllocN(len(cps)+1, 4)
	if err != nil {
		return 0, err
	}
	for i, r := range cps {
		t.in.PutU32(p+4*int32(i), uint32(r))
	}
	return p, nil
}
