package wisptest_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// TestResumeAndRespawn checks that attach streams resume like a session's: output frames carry raw offsets, a
// resume from one replays the output and size changes after it, and a respawn stream outlives the program's end and
// reports its respawn.
func TestResumeAndRespawn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	svc := wisptest.New(wisptest.Options{})
	s, err := svc.Start(ctx, api.Spec{Program: api.Program{Argv: []string{"sh"}}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	script := svc.Script(s.ID())
	script.Print("one\r\n")
	if err := s.Resize(ctx, 50, 10); err != nil {
		t.Fatal(err)
	}
	script.Print("two\r\n")
	script.Exit(1)

	from := uint64(len("one\r\n"))
	a, err := s.Attach(ctx, api.AttachOptions{Role: api.RolePreview, From: &from, Respawn: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close(ctx)
	next := func() string {
		t.Helper()
		f, err := a.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch f := f.(type) {
		case api.Output:
			return fmt.Sprintf("output %q @%d", f.Data, f.Offset)
		case api.Resized:
			return fmt.Sprintf("resize %dx%d", f.Cols, f.Rows)
		default:
			return f.FrameType()
		}
	}
	var got []string
	for range 3 {
		got = append(got, next())
	}
	if _, err := s.Respawn(ctx, api.RespawnOptions{}); err != nil {
		t.Fatal(err)
	}
	got = append(got, next())
	want := []string{"resize 50x10", `output "two\r\n" @10`, "exit", "respawn"}
	if strings.Join(got, ", ") != strings.Join(want, ", ") {
		t.Errorf("resumed respawn stream gave %q; want %q", got, want)
	}
}
