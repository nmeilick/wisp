package startfile

import (
	"fmt"
	"strings"
	"testing"
)

func TestUsesThatMultiplyAreRefused(t *testing.T) {
	var b strings.Builder
	for d := range 6 {
		fmt.Fprintf(&b, "steps s%d\n", d)
		for range 10 {
			if d == 5 {
				b.WriteString("    send x\n")
			} else {
				fmt.Fprintf(&b, "    use s%d\n", d+1)
			}
		}
	}
	b.WriteString("start a\n    use s0\n")
	if _, err := Parse("f", b.String()).Plan("a"); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("plan error %v, want the step limit", err)
	}
}

func TestRepeatedChecksNoteABoundedNumberOfTimes(t *testing.T) {
	text := "steps hop\n    send ssh x\n    expect me@x:~$\n    send ls\n    expect $\n" +
		"steps ten\n" + strings.Repeat("    use hop\n", 10) +
		"steps many\n" + strings.Repeat("    use ten\n", 20) +
		"start a\n    send ssh y\n    expect me@y:~$\n    use many\n"
	p, err := Parse("f", text).Plan("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Notes) == 0 || len(p.Notes) > maxNotes {
		t.Fatalf("%d notes, want 1 to %d", len(p.Notes), maxNotes)
	}
}

// FuzzParse parses start files and plans every entry they list, and the groups with an empty script.
func FuzzParse(f *testing.F) {
	f.Add(example, "db1")
	f.Add("start web/*\n    timeout  90s\n    send     ssh %i\n    expect(5s)   me@%i:~$\n    keys a<Enter><C-c>\n", "web/x")
	f.Add("steps b x=%{y} y\n    when q\n        secret %{x}\n    or z\nstart a\n    use b 1\n    ended 3\n    settle 1s\n", "a")
	f.Fuzz(func(t *testing.T, text, id string) {
		file := Parse("f", text)
		_ = file.Problems()
		ids := []string{id}
		for _, e := range file.Entries() {
			if e.Group {
				_, _ = file.Group(e.ID, []string{"sh"}, func(string) (string, error) { return "", nil })
				continue
			}
			ids = append(ids, e.ID)
		}
		for _, id := range ids {
			_, _ = file.Plan(id)
		}
		for _, b := range file.Blocks {
			if b.Kind == KindSteps && len(b.Names) > 0 {
				_, _ = file.PlanUse(b.Names[0], []string{"a", "b"}, id, 0)
			}
		}
	})
}
