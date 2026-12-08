package session_test

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/internal/testproc"
	"github.com/nmeilick/wisp/session"
)

// helperEnv selects the helper program when the test binary runs inside a session.
const helperEnv = "WISP_SESSION_TEST_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) != "" {
		os.Exit(helperShell())
	}
	os.Exit(testproc.Main(m))
}

// helperPromptEnv makes the helper print its value as a prompt before each line it reads.
const helperPromptEnv = "WISP_SESSION_TEST_PROMPT"

// helperShell reads lines and answers each; some lines are commands.
func helperShell() int {
	prompt := os.Getenv(helperPromptEnv)
	fmt.Print("READY\r\n" + prompt)
	sc := bufio.NewScanner(os.Stdin)
	for ; sc.Scan(); fmt.Print(prompt) {
		line := strings.TrimSpace(sc.Text())
		cmd, arg, _ := strings.Cut(line, " ")
		switch cmd {
		case "exit":
			n, _ := strconv.Atoi(arg)
			return n
		case "noecho":
			setEcho(false)
			fmt.Print("ECHO OFF\r\n")
		case "echo":
			setEcho(true)
			fmt.Print("ECHO ON\r\n")
		case "env":
			v, ok := os.LookupEnv(arg)
			fmt.Printf("ENV %s=%s|%v\r\n", arg, v, ok)
		case "alt":
			fmt.Print("\x1b[?1049hALT\r\n")
		case "ask":
			// A query of a color (OSC arg;?), whose answer arrives as input without a line end.
			setCanonical(false)
			fmt.Printf("\x1b]%s;?\x1b\\", arg)
			fmt.Printf("REPLY %q\r\n", readAnswer())
			setCanonical(true)
		default:
			fmt.Printf("GOT:%s\r\n", line)
		}
	}
	return 0
}

// readAnswer reads a terminal's answer to an OSC query from stdin, up to its ST or BEL.
func readAnswer() string {
	var b []byte
	one := make([]byte, 1)
	for len(b) < 256 {
		if n, err := os.Stdin.Read(one); n == 0 || err != nil {
			break
		}
		b = append(b, one[0])
		if one[0] == 0x07 || strings.HasSuffix(string(b), "\x1b\\") {
			break
		}
	}
	return string(b)
}

// allowOutside lets the session record to any absolute path, such as a test's temporary directory.
func allowOutside(c *session.Config) { c.Record.AllowOutsideDir = true }

// startHelper starts the helper shell in a PTY session and waits for its prompt.
func startHelper(t *testing.T, mut func(*session.Config)) *session.Session {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := session.Config{Spec: api.Spec{
		Program: api.Program{Argv: []string{exe}, Env: []string{helperEnv + "=1"}}, Cols: 80, Rows: 24,
	}}
	if mut != nil {
		mut(&cfg)
	}
	s, err := session.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("starting the helper: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	waitMet(t, s, api.Condition{Text: "READY"})
	return s
}

// waitMet waits for a condition and fails unless it held.
func waitMet(t *testing.T, s *session.Session, c api.Condition) api.WaitResult {
	t.Helper()
	res, err := s.Wait(context.Background(), api.Until{Any: []api.Condition{c}, Timeout: api.Duration(10 * time.Second),
		View: &api.ViewSpec{}})
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if res.Outcome != api.OutcomeMet {
		scr := ""
		if res.Screen != nil {
			scr = res.Screen.Text
		}
		t.Fatalf("wait for %+v: outcome %s; screen:\n%s", c, res.Outcome, scr)
	}
	return res
}

// typeLine types a line and an Enter as one batch.
func typeLine(t *testing.T, s *session.Session, line string) api.InputResult {
	t.Helper()
	res, err := s.Input(context.Background(), api.Batch{Steps: []api.Step{{Text: line}, {Keys: []string{"enter"}}}})
	if err != nil {
		t.Fatalf("typing %q: %v", line, err)
	}
	return res
}

func errCode(err error) api.Code {
	if e := api.AsError(err); e != nil {
		return e.Code
	}
	return ""
}
