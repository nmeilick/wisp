package replica

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/testproc"
	"github.com/nmeilick/wisp/session"
)

// helperEnv makes the test binary act as a program in a PTY session: it prints its process ID and exits at the
// first line it reads.
const helperEnv = "WISP_REPLICA_TEST_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		fmt.Printf("READY %d\r\n", os.Getpid())
		bufio.NewScanner(os.Stdin).Scan()
		os.Exit(0)
	}
	os.Exit(testproc.Main(m))
}

func TestFollowsRespawn(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := session.New(ctx, session.Config{Spec: api.Spec{
		Program: api.Program{Argv: []string{exe}, Env: []string{helperEnv + "=1"}}, Cols: 80, Rows: 24,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	first, err := s.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	r := follow(t, s, Options{})
	wait(t, r, api.Condition{Text: fmt.Sprintf("READY %d", first.Process.PID)}, api.OutcomeMet)

	if _, err := s.Input(ctx, api.Batch{Steps: []api.Step{{Text: "bye"}, {Keys: []string{"enter"}}}}); err != nil {
		t.Fatal(err)
	}
	wait(t, r, api.Condition{Ended: true}, api.OutcomeMet)

	again, err := s.Respawn(ctx, api.RespawnOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Until the respawn frame arrives the replica still shows the ended program.
	in := waitChange(t, r, "the respawn", func(in Info) bool { return !in.Ended })
	wait(t, r, api.Condition{Text: fmt.Sprintf("READY %d", again.Process.PID)}, api.OutcomeMet)
	if in.Exit != nil || in.Session.Process == nil || in.Session.Process.PID != again.Process.PID {
		t.Errorf("after the respawn: exit %+v, process %+v; want no exit and pid %d", in.Exit, in.Session.Process,
			again.Process.PID)
	}
	select {
	case <-r.Done():
		t.Fatalf("the replica stopped following: %v", r.Err())
	default:
	}
}
