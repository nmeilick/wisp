package wisptest_test

import (
	"context"
	"fmt"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/wisptest"
)

// A host unit test starts a session through the wisp.Service interface, scripts what it shows, and checks what the
// code under test typed.
func Example() {
	ctx := context.Background()
	svc := wisptest.New(wisptest.Options{})
	s, _ := svc.Start(ctx, api.Spec{Name: "build", Program: api.Program{Argv: []string{"make"}}})
	script := svc.Script(s.ID())

	go script.Print("$ make\r\nok\r\n")
	res, _ := s.Wait(ctx, api.Until{Any: []api.Condition{{Text: "ok"}}})
	_, _ = s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "exit"}, {Keys: []string{"enter"}}}})
	script.Exit(0)

	info, _ := s.Status(ctx)
	fmt.Println(res.Outcome, len(script.Inputs()), info.Process.State)
	// Output: met 1 ended
}
