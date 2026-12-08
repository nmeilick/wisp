package sweep

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

func TestParseSizes(t *testing.T) {
	got, err := ParseSizes("60..64x40, 80x10..12", 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []Size{{60, 40}, {62, 40}, {64, 40}, {80, 10}, {80, 12}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := ParseSizes("1..300x1..300", 1); err == nil {
		t.Fatal("more than 256 sizes accepted")
	}
}

// tui is a bridge whose program draws its width at the right edge of the top row and a footer on the last row, and
// draws again after every resize.
func tui(t *testing.T, ctx context.Context, svc *service.Service) (api.ID, func()) {
	t.Helper()
	sess, err := svc.Start(ctx, api.Spec{Transport: api.TransportBridge, Name: "tui", Cols: 30, Rows: 8})
	if err != nil {
		t.Fatal(err)
	}
	feed, err := sess.Feed(ctx, api.FeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	draw := func(cols, rows int) {
		label := fmt.Sprintf("W=%d", cols)
		out := fmt.Sprintf("\x1b[2J\x1b[1;%dH%s\x1b[%d;1Hfooter", cols-len(label)+1, label, rows)
		_ = feed.Send(ctx, api.Output{Data: []byte(out)})
	}
	draw(30, 8)
	go func() {
		for {
			f, err := feed.Recv(context.Background())
			if err != nil {
				return
			}
			if r, ok := f.(api.Resized); ok {
				draw(r.Cols, r.Rows)
			}
		}
	}()
	return sess.ID(), func() { _ = feed.Close(ctx) }
}

func TestSweepReportsChangesFindsAndSavesScreens(t *testing.T) {
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go svc.Run(context.Background())
	defer svc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	id, stop := tui(t, ctx, svc)
	defer stop()
	dir := filepath.Join(t.TempDir(), "out", "screens") // created by the sweep
	finds := []Find{{Name: "width", Text: "W="}, {Name: "foot", Text: "footer"}}
	rep, err := Sweep(ctx, svc.Session(id), Options{Sizes: []Size{{40, 10}, {40, 10}, {50, 6}}, Finds: finds,
		Settled: 50 * time.Millisecond, Timeout: 2 * time.Second, Dir: dir, PNG: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Stopped != "" || len(rep.Steps) != 3 {
		t.Fatalf("report %+v", rep)
	}
	first := rep.Steps[0]
	if first.What != WhatChanged || first.Bytes == 0 || first.Finds[0].Row != 1 || first.Finds[0].Right != 3 ||
		first.Finds[0].Col != 37 || first.Finds[1].Row != 10 {
		t.Fatalf("first step %+v", first)
	}
	if rep.Steps[1].What != WhatSame || rep.Steps[2].Finds[1].Row != 6 {
		t.Fatalf("steps %+v", rep.Steps[1:])
	}
	if rep.Back != "same" {
		t.Fatalf("back at the start: %q", rep.Back)
	}
	for _, f := range []string{"40x10.txt", "40x10.png", "50x6.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	if text := rep.Text(finds); !strings.Contains(text, "changed") || !strings.Contains(text, "back at 30x8: same") {
		t.Fatalf("report text:\n%s", text)
	}
	in, err := svc.Session(id).Status(ctx)
	if err != nil || in.Terminal.Cols != 30 || in.Terminal.Rows != 8 || in.Clients.Writer != nil {
		t.Fatalf("after the sweep: %+v %+v, %v", in.Terminal, in.Clients, err)
	}
}

func TestRefineFindsTheEdgeAndRangesMerge(t *testing.T) {
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	go svc.Run(context.Background())
	defer svc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	id, stop := tui(t, ctx, svc)
	defer stop()
	finds := []Find{{Name: "forty", Text: "W=4"}}
	rep, err := Sweep(ctx, svc.Session(id), Options{Sizes: []Size{{32, 8}, {46, 8}}, Finds: finds, Refine: true,
		Settled: 50 * time.Millisecond, Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	var cols []int
	for _, s := range rep.Steps {
		cols = append(cols, s.Size.Cols)
	}
	if fmt.Sprint(cols) != "[32 39 40 42 46]" {
		t.Fatalf("measured widths %v", cols)
	}
	text := rep.Text(finds)
	if !strings.Contains(text, "32..39x8") || !strings.Contains(text, "40..46x8") || !strings.Contains(text, "1:37..43 right=2") {
		t.Fatalf("report:\n%s", text)
	}
}

func TestNearFindsPrefixesAndSplits(t *testing.T) {
	wrapped := []string{"    Review PR #42 (picker", "    redesign) today"}
	p := near(wrapped, 25, "Review PR #42 (picker redesign)", false, anchor{row: 1, col: 5, cols: 60})
	if p.State != StateSplit || p.Prefix != "Review PR #42 (picker" || p.Col != 5 {
		t.Fatalf("split: %+v", p)
	}
	cut := []string{"    Review PR #4"}
	p = near(cut, 16, "Review PR #42 (picker)", false, anchor{row: 1, col: 5, cols: 60})
	if p.State != StatePrefix || p.Prefix != "Review PR #4" {
		t.Fatalf("prefix: %+v", p)
	}
	if p := near([]string{"    Re"}, 6, "Review", false, anchor{row: 1, col: 5, cols: 60}); !p.Absent() {
		t.Fatalf("a part shorter than half: %+v", p)
	}
}
