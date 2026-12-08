package term

import (
	"testing"

	"github.com/nmeilick/wisp/api"
)

// TestGuessedCommandRecords replays bash 5 without shell integration (PS1='user@host:~$ ', recorded from a PTY):
// commands are guessed from the lines typed at its prompt, and guessing yields to OSC 133 marks once they appear.
func TestGuessedCommandRecords(t *testing.T) {
	f := newFixture(t, 60, 10)
	steps := []struct{ in, out string }{
		{"", "\x1b[?2004huser@host:~$ "},
		{"ls\r", "ls\r\n\x1b[?2004l\r"},
		{"", "a.txt  b.txt\r\n"},
		{"", "\x1b[?2004huser@host:~$ "},
		{"echo hi\r", "echo hi\r\n\x1b[?2004l\rhi\r\n\x1b[?2004huser@host:~$ "},
		// Tab completion: the line is read from the screen.
		{"cat a.t", "cat a.t"},
		{"\t", "xt "},
		{"\r", "\r\n\x1b[?2004l\r\x1b[?2004huser@host:~$ "},
		// Backspace is applied to the typed line.
		{"echo x\x7fy\r", "echo x\x08\x1b[K"},
		{"", "y\r\n\x1b[?2004l\ry\r\n\x1b[?2004h"},
		{"", "user@host:~$ "},
		// An empty line is no command.
		{"\r", "\r\n\x1b[?2004l\r\x1b[?2004huser@host:~$ "},
	}
	for _, s := range steps {
		if s.in != "" {
			f.Input("", false)
			f.Typed([]byte(s.in))
		}
		f.clock.add(10_000_000)
		f.write(s.out)
	}
	want := []struct{ line, head string }{{"ls", "a.txt  b.txt"}, {"echo hi", "hi"}, {"cat a.txt", ""}, {"echo y", "y"}}
	got := f.Commands(0, 0)
	if len(got) != len(want) {
		t.Fatalf("records %+v", got)
	}
	for i, w := range want {
		c := got[i]
		if !c.Guessed || c.Line != w.line || c.Head != w.head || c.Exit != nil || c.N != uint64(i+1) {
			t.Fatalf("record %d: %+v", i, c)
		}
	}
	if n := len(eventsOf[CommandEnded](f)); n != 4 {
		t.Fatalf("%d command_ended events", n)
	}

	// Once the shell marks its prompt, records come only from the marks.
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07")
	f.Input("", false)
	f.Typed([]byte("pwd\r"))
	f.write("pwd\r\n\x1b]133;C\x07/x\r\n\x1b]133;D;0\x07")
	got = f.Commands(0, 4)
	if len(got) != 1 || got[0].Guessed || got[0].Line != "pwd" || got[0].Exit == nil {
		t.Fatalf("records after marks %+v", got)
	}
	if info := f.Info(); info.Shell.Commands != 5 || info.Shell.State != api.ShellUnknown {
		t.Fatalf("shell %+v", info.Shell)
	}
}

// TestRecordsOfAPauseAreMarked checks that a command running at any time during a pause ends with Paused set.
func TestRecordsOfAPauseAreMarked(t *testing.T) {
	f := newFixture(t, 40, 10)
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07ls\r\n\x1b]133;C\x07")
	f.SetPaused(true)
	f.SetPaused(false)
	f.write("a\r\n\x1b]133;D;0\x07\x1b]133;A\x07$ \x1b]133;B\x07true\r\n\x1b]133;C\x07\x1b]133;D;0\x07")
	if got := f.Commands(0, 0); len(got) != 2 || !got[0].Paused || got[1].Paused {
		t.Fatalf("records %+v", got)
	}
}

// TestRecordsSayWhoTyped checks that marked and guessed records name who sent the input that started them, and that
// the shell's last exit follows the latest record, guessed ones included.
func TestRecordsSayWhoTyped(t *testing.T) {
	f := newFixture(t, 40, 10)
	f.write("\x1b]133;A\x07$ \x1b]133;B\x07")
	f.Input("nm@laptop", false)
	f.Typed([]byte("false\r"))
	f.write("false\r\n\x1b]133;C\x07\x1b]133;D;1\x07")
	f.clock.add(10_000_000)
	f.write("user@host:~$ ")
	f.Input("helper", true)
	f.Typed([]byte("ls\r"))
	f.clock.add(10_000_000)
	f.write("ls\r\na\r\nuser@host:~$ ")
	got := f.Commands(0, 0)
	if len(got) != 2 || got[0].By != "nm@laptop" || got[0].Assistant || got[1].By != "helper" || !got[1].Assistant ||
		!got[1].Guessed {
		t.Fatalf("records %+v", got)
	}
	if info := f.Info(); info.Shell.LastExit != nil {
		t.Fatalf("last exit %d after a guessed record", *info.Shell.LastExit)
	}
}
