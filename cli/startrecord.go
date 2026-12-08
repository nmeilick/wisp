package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/drawn/startfile"
	"github.com/nmeilick/wisp/record"
	"github.com/nmeilick/wisp/term"
)

// recordStart writes a start block from a login done once by hand ('start --record'): the session records a trace
// (the screen as it changes, and each input) into a private file, which is read after the person detaches and
// removed; typed passwords are left out of it. The block is shown and appended to the start file when the person
// agrees.
func (a *app) recordStart(ctx context.Context, cmd *cobra.Command, id string, argv []string) error {
	term := a.terminal()
	if term == nil {
		return usage("--record needs a terminal: you log in by hand while it records")
	}
	if a.where(false).Remote != "" {
		return usage("--record records into a file on this machine; it does not work with a remote server")
	}
	if err := api.CheckName(id); err != nil {
		return usage("--record %q: %v", id, err)
	}
	path, _ := a.startFilePath()
	if path == "" {
		return fail("no start file to write to (%sSTART is empty, or HOME is not set)", a.prefix)
	}
	file, err := a.loadStartFile(cmd)
	if err != nil {
		return err
	}
	if file != nil && file.StartFor(id) != nil {
		return fail("%s has a start block for '%s' already: pick another id, or edit the file", path, id)
	}
	dir := a.stateDir()
	if dir == "" {
		return fail("no private directory for the recording (HOME is not set)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	private, err := os.MkdirTemp(dir, "record-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(private)
	trace := filepath.Join(private, "login.trace")
	svc, err := a.service(ctx)
	if err != nil {
		return err
	}
	wdir, err := wd(a.cfg.Getwd)
	if err != nil {
		return err
	}
	spec := api.Spec{Name: id, Program: api.Program{Argv: argv, Dir: wdir, Env: a.programEnv(false, nil)},
		Record: &api.RecordingSpec{Format: api.RecordTrace, Path: trace, Input: true, Secrets: api.SecretsDrop}}
	if len(spec.Program.Argv) == 0 {
		spec.Program.Argv = a.shell()
	}
	if c, r, err := term.Size(); err == nil && c > 0 && r > 0 {
		spec.Cols, spec.Rows = min(c, api.MaxCols), min(r, api.MaxRows)
	}
	s, err := svc.Start(ctx, spec)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "%s: recording %s: log in by hand, then press the detach key\n", a.name, id)
	f := attachFlags{}
	if err := a.attachTo(ctx, cmd, s, &f, term); err != nil && codeOf(err) != 0 {
		_, _ = s.StopRecording(context.WithoutCancel(ctx))
		return err
	}
	if _, err := s.StopRecording(context.WithoutCancel(ctx)); err != nil {
		return err
	}
	fh, err := os.Open(trace)
	if err != nil {
		return fail("reading the recording: %v", err)
	}
	block, err := blockFromTrace(fh, id, argv)
	fh.Close()
	if err != nil {
		return fail("reading the recording: %v", err)
	}
	rb := startfile.Parse(path, block)
	if p := rb.Problems(); len(p) > 0 {
		return fail("the recorded block does not read back (%s); nothing was written:\n%s", p[0].Text, block)
	}
	if _, err := rb.Plan(id); err != nil {
		return fail("the recorded block does not plan (%v); nothing was written:\n%s", err, block)
	}
	fmt.Fprintf(a.stdout, "%s", block)
	answer, err := a.promptLine(ctx, fmt.Sprintf("append this block to %s? [y/N] ", path), true)
	if err != nil || (answer != "y" && answer != "yes") {
		fmt.Fprintln(a.stderr, "nothing was written")
		return nil
	}
	return appendBlock(path, block)
}

// appendBlock appends a block to the start file, which it creates (readable by this user only) when missing.
func appendBlock(path, block string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	sep := ""
	if len(old) > 0 {
		sep = "\n"
		if !strings.HasSuffix(string(old), "\n") {
			sep = "\n\n"
		}
	}
	if _, err := io.WriteString(fh, sep+block); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// blockFromTrace turns a recorded login into a start block: before each line typed, an expect of the prompt the
// cursor's line showed, then a send of what was typed (a secret for hidden input), and at the end an expect of the
// prompt the session stopped at.
func blockFromTrace(r io.Reader, id string, argv []string) (string, error) {
	tr, err := record.NewTraceReader(r)
	if err != nil {
		return "", err
	}
	h := tr.Header()
	emu, err := term.New(term.Options{Cols: h.Cols, Rows: h.Rows})
	if err != nil {
		return "", err
	}
	defer func() { emu.Close() }()
	var lines []string
	if len(argv) > 0 {
		var ws []string
		for _, w := range argv {
			ws = append(ws, commandWord(w))
		}
		lines = append(lines, "command "+strings.Join(ws, " "))
	}
	var typed []byte
	prompt := ""
	secret := false
	// lineStart notes the prompt when the first key of a line is typed. A trace writes a line before its echo, also
	// the placeholder of a hidden one before the mask characters a prompt may show.
	lineStart := func() {
		if len(typed) == 0 && !secret {
			prompt = cursorPrompt(emu)
		}
	}
	flush := func() {
		if prompt != "" {
			lines = append(lines, "expect "+literal(prompt))
		}
		switch {
		case secret:
			lines = append(lines, "secret")
		case len(typed) > 0:
			lines = append(lines, inputLine(typed))
		default:
			lines = append(lines, "keys <Enter>")
		}
		typed, prompt, secret = nil, "", false
	}
	for {
		ev, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		frame := ev.Frame
		if _, ok := frame.(record.TypedLine); ok {
			// The trace drops suspected secrets; a line typed without echo becomes a secret step too, so a password
			// at a prompt the recorder did not know never lands in the file.
			frame = record.Secret{}
		}
		switch f := frame.(type) {
		case api.Output:
			_ = emu.Write(f.Data)
		case api.Redraw:
			_ = emu.Write(f.Data)
		case api.Reset:
			emu.Close()
			if emu, err = term.New(term.Options{Cols: f.Cols, Rows: f.Rows}); err != nil {
				return "", err
			}
		case api.Resized:
			_ = emu.Resize(f.Cols, f.Rows)
		case record.Secret:
			lineStart()
			secret = true
		case api.Input:
			if secret && len(typed) == 0 {
				// The hidden line ended: its Enter was hidden too.
				flush()
			}
			for _, b := range f.Data {
				switch b {
				case '\r', '\n':
					lineStart()
					flush()
				case 0x7f, 8:
					if len(typed) > 0 {
						typed = typed[:len(typed)-1]
					}
				default:
					lineStart()
					typed = append(typed, b)
				}
			}
		}
	}
	if secret {
		flush()
	}
	if p := cursorPrompt(emu); p != "" {
		lines = append(lines, "expect "+literal(p))
	}
	if len(typed) > 0 {
		lines = append(lines, "# typed without Enter before the detach: "+quoteValue(string(typed)))
	}
	var b strings.Builder
	b.WriteString("start " + id + "\n")
	for _, l := range lines {
		b.WriteString("    " + l + "\n")
	}
	return b.String(), nil
}

// cursorPrompt is the text left of the cursor on its line, without trailing blanks.
func cursorPrompt(emu *term.Terminal) string {
	scr, err := emu.Screen(api.ViewSpec{})
	if err != nil {
		return ""
	}
	rows := strings.Split(scr.Text, "\n")
	row, col := scr.Cursor.Row, scr.Cursor.Col
	if row < 1 || row > len(rows) {
		return ""
	}
	line := []rune(rows[row-1])
	if col-1 < len(line) {
		line = line[:max(col-1, 0)]
	}
	return strings.TrimSpace(string(line))
}

// inputLine is a send of printable text, or a keys line for text with control keys.
func inputLine(typed []byte) string {
	var keys strings.Builder
	plain := true
	for _, c := range string(typed) {
		switch {
		case c == '\t':
			keys.WriteString("<Tab>")
			plain = false
		case c == 0x1b:
			keys.WriteString("<Esc>")
			plain = false
		case c < 0x20:
			keys.WriteString("<C-" + string(rune('a'+c-1)) + ">")
			plain = false
		case c == '<':
			keys.WriteString("<LT>")
		default:
			keys.WriteRune(c)
		}
	}
	if plain {
		return "send " + literal(string(typed))
	}
	return "keys " + literal(keys.String()+"<Enter>")
}

// literal is a start-file value that reads back as s: % doubled, so nothing is expanded, and quoted when needed.
func literal(s string) string { return quoteValue(strings.ReplaceAll(s, "%", "%%")) }

// commandWord is one word of a command line that reads back as w.
func commandWord(w string) string {
	w = strings.ReplaceAll(w, "%", "%%")
	if w == "" || strings.ContainsAny(w, " \t\"\\") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(w) + `"`
	}
	return w
}

// quoteValue quotes a start-file value whose blanks at either end would be lost, or which starts with a quote.
func quoteValue(s string) string {
	if s == "" || s != strings.TrimSpace(s) || strings.HasPrefix(s, `"`) {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return s
}
