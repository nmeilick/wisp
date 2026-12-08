package vt

import (
	"errors"
	"strings"
	"testing"
)

func TestSearchFindsAndSelectsMatches(t *testing.T) {
	term := newTerm(t, Options{Cols: 30, Rows: 4, ScrollbackLines: 1000})
	for i := range 6 {
		term.WriteString(strings.Repeat(" ", i) + "needle\r\n")
	}
	s, err := term.NewSearch()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetNeedle("NEEDLE"); err != nil {
		t.Fatal(err)
	}
	if err := s.Run(); err != nil {
		t.Fatal(err)
	}
	if s.Total() != 6 || s.Status() != SearchStatusComplete || s.Needle() != "NEEDLE" {
		t.Fatalf("total %d status %v", s.Total(), s.Status())
	}
	matches, err := s.Matches()
	if err != nil || len(matches) != 6 {
		t.Fatalf("matches %v %v", matches, err)
	}
	if matches[0].Start != scr(5, 5) || matches[0].End != scr(10, 5) || matches[5].Start != scr(0, 0) {
		t.Fatalf("match order %+v", matches)
	}
	if err := s.Next(); err != nil {
		t.Fatal(err)
	}
	i, m, ok := s.Selected()
	if !ok || i != 0 || m != matches[0] {
		t.Fatalf("selected %d %+v %v", i, m, ok)
	}
	s.Next()
	if i, m, _ := s.Selected(); i != 1 || m != matches[1] {
		t.Fatalf("after next %d %+v", i, m)
	}
	s.Prev()
	if i, _, _ := s.Selected(); i != 0 {
		t.Fatalf("after prev %d", i)
	}
}

func TestSearchMatchesSurviveScrolling(t *testing.T) {
	term := newTerm(t, Options{Cols: 30, Rows: 4, ScrollbackLines: 1000})
	term.WriteString("find me\r\n")
	s, _ := term.NewSearch()
	defer s.Close()
	s.SetNeedle("find")
	s.Run()
	for range 10 {
		term.WriteString("filler\r\n")
	}
	if err := s.Run(); err != nil {
		t.Fatal(err)
	}
	matches, err := s.Matches()
	if err != nil || len(matches) != 1 || matches[0].Start != scr(0, 0) {
		t.Fatalf("matches %+v %v", matches, err)
	}
	term.Close()
	if err := s.Run(); !errors.Is(err, ErrClosed) {
		t.Fatalf("run after close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
