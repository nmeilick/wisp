package vt

import "testing"

func TestWidthTables(t *testing.T) {
	term := newTerm(t, Options{})
	for _, c := range []struct {
		r    rune
		want int
	}{{'a', 1}, {'界', 2}, {0x0301, 0}, {'😀', 2}} {
		if got := term.CodepointWidth(c.r); got != c.want {
			t.Errorf("CodepointWidth(%U) = %d, want %d", c.r, got, c.want)
		}
	}
	if n, w := term.GraphemeWidth([]rune("👍🏻x")); n != 2 || w != 2 {
		t.Errorf("GraphemeWidth thumbs up with skin tone = %d, %d", n, w)
	}
	if got := term.StringWidth("é界a"); got != 4 {
		t.Errorf("StringWidth = %d, want 4", got)
	}
}
