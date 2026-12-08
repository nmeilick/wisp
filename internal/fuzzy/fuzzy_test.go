package fuzzy

import (
	"slices"
	"strings"
	"testing"
)

func TestRankPrefersWordStartsAndRuns(t *testing.T) {
	texts := []string{"read-only", "detach", "record", "take control", "#12 deploy", "member db"}
	got := func(q string) []string {
		var out []string
		for _, h := range Rank(q, texts) {
			out = append(out, texts[h.Index])
		}
		return out
	}
	if g := got("det"); len(g) == 0 || g[0] != "detach" {
		t.Fatalf("det: %v", g)
	}
	if g := got("tc"); len(g) == 0 || g[0] != "take control" {
		t.Fatalf("tc should prefer the word starts of take control: %v", g)
	}
	if g := got("12"); !slices.Equal(g, []string{"#12 deploy"}) {
		t.Fatalf("12: %v", g)
	}
	if g := got("xyz"); len(g) != 0 {
		t.Fatalf("xyz matched %v", g)
	}
	if g := got(""); !slices.Equal(g, texts) {
		t.Fatalf("the empty query changed the order: %v", g)
	}
	_, pos, ok := Match("RO", "read-only")
	if !ok || !slices.Equal(pos, []int{0, 5}) {
		t.Fatalf("RO in read-only: %v %v", pos, ok)
	}
}

func TestMatchStaysBoundedOnLongInput(t *testing.T) {
	long := strings.Repeat("ab", 10000)
	if _, pos, ok := Match(strings.Repeat("a", 1000), long); !ok || len(pos) != MaxQuery {
		t.Fatalf("a long query over a long text: %d positions, ok %v", len(pos), ok)
	}
	if _, _, ok := Match("é", "café au lait"); !ok {
		t.Fatal("a non-ASCII rune did not match")
	}
}
