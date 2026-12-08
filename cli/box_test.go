package cli

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/service"
)

func TestRunOverReportsAHeldBoxOfARealServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the box's program is a POSIX shell")
	}
	svc, err := service.New(service.Config{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- svc.Run(context.Background()) }()
	t.Cleanup(func() { svc.Close(); <-done })
	ctx := context.Background()
	if _, err := svc.Start(ctx, api.Spec{Name: "under", Transport: api.TransportBridge}); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t)
	h.wrap = svc
	res := make(chan out, 1)
	go func() { res <- h.run("run", "--over", "under", "--", "/bin/sh", "-c", "read x; exit 7") }()
	var box api.ID
	eventually(t, "the box", func() bool {
		list, _ := svc.List(ctx, api.Filter{})
		for _, in := range list {
			if in.Over != nil && in.Over.Under != nil {
				box = in.ID
			}
		}
		return box != ""
	})
	att, err := svc.Session(box).Attach(ctx, api.AttachOptions{Role: api.RoleWriter, Label: "test"})
	if err != nil {
		t.Fatal(err)
	}
	defer att.Close(ctx)
	if err := att.Send(ctx, api.Input{Data: []byte("y\r")}); err != nil {
		t.Fatal(err)
	}
	r := <-res
	want := "ended " + string(box) + " exit=7 held=yes shown=yes"
	if r.code != 7 || !strings.Contains(r.stdout, want) {
		t.Fatalf("run --over: %+v, want %q", r, want)
	}
}
