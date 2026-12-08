package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nmeilick/wisp"
	"github.com/nmeilick/wisp/api"
	"github.com/nmeilick/wisp/record"
)

func (a *app) recordCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "record",
		Short: "record sessions: start, mark, rotate, status, stop, live",
		Long: `A session records into one file at a time, which the server writes: asciicast v2 (FILE.cast; playable with
'play' and asciinema) or a trace (FILE.trace: output, input, resizes, marks, and modes with exact timing). 'record
live' instead receives the live recording stream and writes the file here, in this process, which works with any
server, also a remote one.

Input is recorded as typed, also keys typed into full-screen programs. A line that looks like a secret (typed while
the terminal hid input, as sudo and ssh password prompts do, or typed without echo at a prompt that asks for a
password, PIN, token, or the like) is marked as a suspected secret with the prompt it answered, and 'play --input'
masks it unless --reveal-secrets. --secrets seal stores such lines encrypted to an auditor's public key ('record
keygen') instead, and --secrets drop leaves them out. Any rule can be fooled: a program that fakes a password prompt
gets its input marked, and with drop left out, so strict audits use mark or seal. A 'do --secret' is never recorded.
Lines the program printed nothing for are marked unechoed. --passwords records every line as typed without marks.
'record live' follows the same rules. A server's recording policy ('daemon run --help') can require sealing, a
mode, or input; recordings that ask for less are refused, and only owners may stop one.`,
		Args: noArgs,
	}
	var w waitFlags
	var format string
	var input, passwords, jsonOut bool
	var secrets, sealKey, secretPrompt string
	var max time.Duration
	maxFlag := durationFlag{d: &max}
	var rotate int64
	start := &cobra.Command{
		Use:   "start <session> [FILE] [conditions] [--max DUR]",
		Short: "start a recording",
		Long: `Starts recording the session into FILE (relative to your working directory), or into the server's recording
directory when FILE is left out. The extension or --format chooses the format. Conditions (as for 'wait', without
--fail) and --max stop the recording on the server.`,
		Example: `  wisp record start 2 demo.cast
  wisp record start 2 flow.trace -m 'Tests passed' -e --max 10m`,
		Args: rangeArgs(1, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			file := ""
			if len(args) == 2 {
				file = args[1]
			}
			spec, err := recordSpec(file, format, a.cfg.Getwd)
			if err != nil {
				return err
			}
			conds, err := w.conds()
			if err != nil {
				return err
			}
			spec.Until, spec.Input, spec.Passwords, spec.Max, spec.RotateBytes = conds, input, passwords, api.Duration(max), rotate
			if spec.Secrets, spec.SealKey, err = a.secretsArgs(secrets, sealKey); err != nil {
				return err
			}
			spec.SecretPrompt = secretPrompt
			if err := spec.Validate(api.DefaultLimits()); err != nil {
				return usage("%s", describeAPIError(api.AsError(err)))
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			rec, err := s.StartRecording(ctx, spec)
			if err != nil {
				return err
			}
			if jsonOut {
				return a.printJSON(rec)
			}
			fmt.Fprintln(a.stdout, rec.Path)
			return nil
		},
	}
	sf := start.Flags()
	sf.StringVar(&format, "format", "", "cast or trace (default: from FILE's extension, else cast)")
	w.rec.condFlags(sf, false)
	modFlags(sf, &w.mods, false)
	sf.Var(&maxFlag, "max", "stop after DUR")
	sf.BoolVar(&input, "input", false, "record input in a cast too (a trace always has it)")
	sf.BoolVar(&passwords, "passwords", false, "record every line as typed, without secret marks")
	sf.StringVar(&secrets, "secrets", "", "what to do with suspected secrets: mark (default), seal, or drop")
	sf.StringVar(&sealKey, "seal-key", "", "seal suspected secrets to this public key, or the key file holding it")
	sf.StringVar(&secretPrompt, "secret-prompt", "", "the regular expression a prompt asking for a secret matches")
	sf.Int64Var(&rotate, "rotate-bytes", 0, "with cast: seal the file and start the next whenever it grows past N bytes")
	sf.BoolVarP(&jsonOut, "json", "j", false, "print the recording's state as JSON")

	simple := func(use, short string, nargs int, do func(context.Context, wisp.Session, []string) (any, string, error)) *cobra.Command {
		var j bool
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  exactArgs(nargs, strings.SplitN(use, " ", 2)[1]),
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := a.session(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				v, line, err := do(cmd.Context(), s, args[1:])
				if err != nil {
					return err
				}
				if j {
					return a.printJSON(v)
				}
				if line != "" {
					fmt.Fprintln(a.stdout, line)
				}
				return nil
			},
		}
		c.Flags().BoolVarP(&j, "json", "j", false, "print the answer as JSON")
		return c
	}
	stop := simple("stop <session>", "stop the recording and say how it stopped", 1,
		func(ctx context.Context, s wisp.Session, _ []string) (any, string, error) {
			rec, err := s.StopRecording(ctx)
			if err != nil {
				return nil, "", err
			}
			path := rec.Path
			if path == "" && len(rec.Segments) > 0 {
				path = rec.Segments[len(rec.Segments)-1].Path
			}
			return rec, strings.TrimSpace(string(rec.Reason) + " " + path), nil
		})
	mark := simple("mark <session> LABEL", "place a labelled mark into the recording", 2,
		func(ctx context.Context, s wisp.Session, args []string) (any, string, error) {
			m := api.MarkRequest{Label: args[0]}
			if err := m.Validate(); err != nil {
				return nil, "", usage("%s", describeAPIError(api.AsError(err)))
			}
			return map[string]any{"session": s.ID(), "label": args[0]}, "", s.MarkRecording(ctx, m)
		})
	rotateCmd := simple("rotate <session>", "seal the current file and continue in a new one", 1,
		func(ctx context.Context, s wisp.Session, _ []string) (any, string, error) {
			rec, err := s.RotateRecording(ctx)
			if err != nil {
				return nil, "", err
			}
			if rec.SealError != "" {
				fmt.Fprintf(a.stderr, "%s: sealing the previous file failed: %s\n", a.name, rec.SealError)
			}
			return rec, rec.Path, nil
		})
	status := simple("status <session>", "show the active recording and the completed files", 1,
		func(ctx context.Context, s wisp.Session, _ []string) (any, string, error) {
			rec, err := s.Recording(ctx)
			if err != nil {
				return nil, "", err
			}
			var b strings.Builder
			if rec.Active {
				fmt.Fprintf(&b, "active %s %s %d bytes since %s", rec.Format, rec.Path, rec.Bytes, rec.Started.Local().Format(time.TimeOnly))
			} else {
				b.WriteString("inactive")
			}
			for _, seg := range rec.Segments {
				fmt.Fprintf(&b, "\nsegment %s %d bytes %s", seg.Path, seg.Bytes, seg.Reason)
			}
			return rec, b.String(), nil
		})
	cmd.AddCommand(status, start, mark, rotateCmd, stop, a.recordLiveCommand(), a.recordKeygenCommand())
	return cmd
}

// secretsArgs checks a secrets mode flag and reads a seal key flag: the key itself, or a file holding it.
func (a *app) secretsArgs(mode, key string) (api.SecretMode, string, error) {
	m := api.SecretMode(mode)
	switch m {
	case "", api.SecretsMark, api.SecretsSeal, api.SecretsDrop:
	default:
		return "", "", usage("secrets mode %q: give mark, seal, or drop", mode)
	}
	if key == "" {
		return m, "", nil
	}
	if !strings.HasPrefix(key, api.SealKeyPrefix) {
		b, err := os.ReadFile(key)
		if err != nil {
			return "", "", usage("seal key: %v", err)
		}
		key = strings.TrimSpace(string(b))
	}
	if _, err := api.ParseSealKey(key); err != nil {
		return "", "", usage("seal key: %v", err)
	}
	return m, key, nil
}

func (a *app) recordKeygenCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "keygen FILE",
		Short: "make an auditor key pair for sealed recordings",
		Long: `Writes a new private key to FILE (readable only by you) and its public key to FILE.pub, and prints the
public key. Give the public key to recordings (record start --seal-key, or seal_key in the [daemon] section of the
config file); they then store suspected secrets encrypted to it, and only 'play --input --key FILE' opens them. Keep
FILE away from the machines that record.`,
		Example: `  wisp record keygen ~/audit.key
  wisp record start 2 audit.trace --seal-key ~/audit.key.pub`,
		Args: exactArgs(1, "FILE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			public, private, err := record.NewSealKeys()
			if err != nil {
				return fail("%v", err)
			}
			if err := writeNewFile(args[0], private+"\n", 0o600); err != nil {
				return fail("%v", err)
			}
			if err := writeNewFile(args[0]+".pub", public+"\n", 0o644); err != nil {
				os.Remove(args[0])
				return fail("%v", err)
			}
			fmt.Fprintln(a.stdout, public)
			return nil
		},
	}
}

// writeNewFile writes a file that must not exist yet.
func writeNewFile(path, content string, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// printTyped lists a recording's typed input: time, mark, prompt, and the text, quoted.
func (a *app) printTyped(r io.Reader, reveal bool, keyFile string, jsonOut bool) error {
	o := record.TypedOptions{Reveal: reveal}
	if keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return fail("--key: %v", err)
		}
		if o.Key, err = record.NewUnsealer(string(b)); err != nil {
			return fail("--key: %v", err)
		}
	}
	lines, err := record.Typed(r, o)
	if err != nil {
		return fail("%v", err)
	}
	if jsonOut {
		type entry struct {
			At      api.Duration `json:"at_ms"`
			Data    *string      `json:"data,omitzero"`
			Mark    string       `json:"mark,omitzero"`
			Prompt  string       `json:"prompt,omitzero"`
			Masked  bool         `json:"masked,omitzero"`
			Sealed  bool         `json:"sealed,omitzero"`
			Dropped bool         `json:"dropped,omitzero"`
			// Unopened is a sealed line the key does not open.
			Unopened bool `json:"unopened,omitzero"`
		}
		out := []entry{}
		for _, l := range lines {
			e := entry{At: api.Duration(l.At), Mark: l.Mark, Prompt: l.Prompt, Masked: l.Masked, Sealed: l.Sealed, Dropped: l.Dropped,
				Unopened: l.Unopened}
			if l.Data != nil {
				s := string(l.Data)
				e.Data = &s
			}
			out = append(out, e)
		}
		return a.printJSON(map[string]any{"input": out})
	}
	for _, l := range lines {
		text := strconv.Quote(string(l.Data))
		switch {
		case l.Dropped:
			text = "(left out)"
		case l.Unopened:
			text = record.MaskText + " (does not open with this key)"
		case l.Masked:
			text = record.MaskText
		}
		var note string
		switch {
		case l.Mark == record.MarkSecret || l.Dropped:
			note = fmt.Sprintf(" [secret at %q]", l.Prompt)
		case l.Mark == record.MarkUnechoed:
			note = " [unechoed]"
		}
		fmt.Fprintf(a.stdout, "%s %s%s\n", formatDuration(l.At), text, note)
	}
	return nil
}

func (a *app) recordLiveCommand() *cobra.Command {
	var format string
	var input, passwords bool
	var secrets, sealKey string
	var max time.Duration
	maxFlag := durationFlag{d: &max}
	cmd := &cobra.Command{
		Use:   "live <session> [FILE|-]",
		Short: "record the live stream into a file here",
		Long: `Receives the session's live recording stream and writes it to FILE ('-' or nothing: stdout) as asciicast v2
or a trace, until the session ends, --max passes, or this command is interrupted. The server writes nothing to disk.
A slow disk or link loses nothing: the server keeps what this command has not read yet up to its live retention
(on_slow retain), and only past it skips ahead, which the recording marks as "gap: output lost".`,
		Example: `  wisp record live build build.cast
  wisp record live build - --max 1m > part.cast`,
		Args: rangeArgs(1, 2, "<session>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := "-"
			if len(args) == 2 {
				out = args[1]
			}
			if format == "" {
				format = "cast"
				if strings.HasSuffix(strings.ToLower(out), ".trace") {
					format = "trace"
				}
			}
			if format != "cast" && format != "trace" {
				return usage("--format %q: expected cast or trace", format)
			}
			s, err := a.session(ctx, args[0])
			if err != nil {
				return err
			}
			var w io.Writer = a.stdout
			if out != "-" {
				f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err != nil {
					return fail("%v", err)
				}
				defer f.Close()
				w = f
			}
			if max > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, max)
				defer cancel()
			}
			o := api.AttachOptions{Input: input || format == "trace", Passwords: passwords}
			if o.Secrets, o.SealKey, err = a.secretsArgs(secrets, sealKey); err != nil {
				return err
			}
			err = liveRecord(ctx, s, w, format, o)
			if errors.Is(err, context.DeadlineExceeded) && max > 0 {
				return nil
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&format, "format", "", "cast or trace (default: from FILE's extension, else cast)")
	f.BoolVar(&input, "input", false, "record input too (a trace always has it)")
	f.BoolVar(&passwords, "passwords", false, "with --input: record every line as typed, without secret marks")
	f.StringVar(&secrets, "secrets", "", "with --input: what to do with suspected secrets: mark (default), seal, or drop")
	f.StringVar(&sealKey, "seal-key", "", "with --input: seal suspected secrets to this public key, or the key file holding it")
	f.Var(&maxFlag, "max", "stop after DUR")
	return cmd
}

// gapLabel marks where a live recording skipped output it fell too far behind to receive; the reset after it
// redraws the picture.
const gapLabel = "gap: output lost"

// liveRecord writes the session's timestamped attach stream as a cast or trace. o carries the input options; marked
// lines come as typed frames, which the server sends sealed or dropped as the secrets mode says.
func liveRecord(ctx context.Context, s wisp.Session, w io.Writer, format string, o api.AttachOptions) error {
	info, err := s.Status(ctx)
	if err != nil {
		return err
	}
	trace := format == "trace"
	input := o.Input
	o.Role, o.Timestamps, o.OnSlow, o.Frames = api.RolePreview, true, api.OnSlowRetain, []string{api.TypeTyped, api.TypeGap}
	att, err := s.Attach(ctx, o)
	if errors.Is(err, api.ClassInvalid) {
		// An older server knows no retain: record as before, ending the stream when this side falls behind.
		o.OnSlow, o.Frames = api.OnSlowEnd, []string{api.TypeTyped}
		att, err = s.Attach(ctx, o)
	}
	if err != nil {
		return err
	}
	defer func() { _ = att.Close(context.WithoutCancel(ctx)) }()
	var start time.Time
	var cast *record.Cast
	var tr *record.Trace
	at := func(t time.Time) time.Duration {
		if t.IsZero() || start.IsZero() {
			return 0
		}
		return max(t.Sub(start), 0)
	}
	for {
		f, err := att.Recv(ctx)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if cast != nil {
				_ = cast.Flush(time.Since(start))
			}
			if tr != nil {
				_ = tr.Stop(time.Since(start), api.RecordRequest, nil)
			}
			return err
		}
		if cast == nil && tr == nil {
			r, ok := f.(api.Reset)
			if !ok {
				continue
			}
			start = time.Now()
			if trace {
				tr, err = record.NewTrace(w, record.TraceHeader{Cols: r.Cols, Rows: r.Rows, Started: start, Name: info.Name})
			} else {
				h := record.Header{Width: r.Cols, Height: r.Rows, Timestamp: start, Env: map[string]string{"TERM": "xterm-256color"}}
				if info.Process != nil {
					h.Command = argvString(info.Process.Argv)
				}
				h.Title = info.Name
				cast, err = record.NewCast(w, h)
			}
			if err != nil {
				return err
			}
			continue
		}
		if tr != nil {
			switch fr := f.(type) {
			case api.Output:
				err = tr.Frame(at(fr.Time), fr)
			case api.Redraw:
				err = tr.Frame(at(fr.Time), fr)
			case api.Input:
				err = tr.Frame(at(fr.Time), fr)
			case api.TypedLine:
				err = tr.Frame(at(fr.Time), record.FromWire(fr))
			case api.Resized, api.Marked, api.Mode, api.Reset:
				err = tr.Frame(time.Since(start), fr)
			case api.Gap:
				if fr.Output {
					err = tr.Frame(time.Since(start), api.Marked{Label: gapLabel, Offset: fr.To})
				}
			case api.Exited:
				return tr.Stop(time.Since(start), api.RecordEnded, &fr.Exit)
			case api.End:
				return tr.Stop(time.Since(start), api.RecordEnded, nil)
			}
		} else {
			switch fr := f.(type) {
			case api.Output:
				err = cast.Output(at(fr.Time), fr.Data)
			case api.Redraw:
				err = cast.Output(at(fr.Time), fr.Data)
			case api.Input:
				if input {
					err = cast.Input(at(fr.Time), fr.Data)
				}
			case api.TypedLine:
				err = cast.Typed(at(fr.Time), record.FromWire(fr))
			case api.Resized:
				err = cast.Resize(time.Since(start), fr.Cols, fr.Rows)
			case api.Marked:
				err = cast.Marker(time.Since(start), record.MarkLabel(fr.Label))
			case api.Gap:
				if fr.Output {
					err = cast.Marker(time.Since(start), gapLabel)
				}
			case api.End:
				return cast.Flush(time.Since(start))
			}
		}
		if err != nil {
			return err
		}
	}
}

func (a *app) playCommand() *cobra.Command {
	var speed float64
	var idle, from time.Duration
	idleFlag := durationFlag{d: &idle}
	var fromText string
	var markers, jsonOut, raw, input, reveal bool
	var keyFile string
	cmd := &cobra.Command{
		Use:   "play FILE",
		Short: "play a recording in this terminal",
		Long: `Plays an asciicast v2 recording or a trace into this terminal with its timing. Escape sequences that make a
terminal answer, clipboard writes, and other control strings are removed, so a recording from someone else cannot type
into this terminal; --raw plays it unchanged. Space pauses and resumes, n skips to the next mark, q or Ctrl-C quits.
--markers lists the marks and exits.

--input lists what was typed and exits. Lines marked as suspected secrets show as ` + record.MaskText + ` with the prompt they
answered; --reveal-secrets shows their text, and --key FILE (from 'record keygen') opens sealed ones. Lines marked
unechoed were typed while the program printed nothing.`,
		Example: `  wisp play demo.cast
  wisp play demo.cast --speed 2 --max-pause 1s --from 30s
  wisp play demo.cast --markers -j
  wisp play audit.trace --input --key ~/audit.key`,
		Args: exactArgs(1, "FILE"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			f, err := os.Open(args[0])
			if err != nil {
				return fail("%v", err)
			}
			defer f.Close()
			if (reveal || keyFile != "") && !input {
				return usage("--reveal-secrets and --key go with --input")
			}
			if input {
				if markers {
					return usage("give --input or --markers, not both")
				}
				return a.printTyped(f, reveal, keyFile, jsonOut)
			}
			if markers {
				ms, err := record.Marks(f)
				if err != nil {
					return fail("%v", err)
				}
				if jsonOut {
					type mark struct {
						At    api.Duration `json:"at_ms"`
						Label string       `json:"label"`
					}
					out := []mark{}
					for _, m := range ms {
						out = append(out, mark{At: api.Duration(m.At), Label: m.Label})
					}
					return a.printJSON(map[string]any{"marks": out})
				}
				for _, m := range ms {
					fmt.Fprintf(a.stdout, "%s %s\n", formatDuration(m.At), m.Label)
				}
				return nil
			}
			if jsonOut {
				return usage("-j goes with --markers or --input")
			}
			o := record.PlayOptions{Speed: speed, IdleCap: idle, Raw: raw}
			if fromText != "" {
				if d, err := parseDuration(fromText); err == nil {
					from = d
					o.StartAt = from
				} else {
					o.StartAtMark = fromText
				}
			}
			term := a.terminal()
			if term == nil {
				return usage("play needs a terminal (use --markers outside one)")
			}
			return a.play(ctx, term, f, o)
		},
	}
	fl := cmd.Flags()
	fl.Float64Var(&speed, "speed", 1, "play N times as fast (above 0)")
	fl.Var(&idleFlag, "max-pause", "shorten longer pauses to DUR")
	fl.StringVar(&fromText, "from", "", "start at a time (30s, 1m30s) or after the first mark matching TEXT")
	fl.BoolVar(&markers, "markers", false, "list the recording's marks and exit")
	fl.BoolVar(&raw, "raw", false, "play the recording unchanged, control strings included")
	fl.BoolVarP(&jsonOut, "json", "j", false, "with --markers or --input: print JSON")
	fl.BoolVar(&input, "input", false, "list what was typed, secrets masked, and exit")
	fl.BoolVar(&reveal, "reveal-secrets", false, "with --input: show the text of suspected secrets")
	fl.StringVar(&keyFile, "key", "", "with --input: open sealed secrets with the private key in FILE")
	return cmd
}

// play runs a playback in raw mode, reading keys for pause, skip, and quit.
func (a *app) play(ctx context.Context, term Terminal, r io.Reader, o record.PlayOptions) error {
	restore, err := term.MakeRaw()
	if err != nil {
		return fail("setting up the terminal: %v", err)
	}
	defer restore()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	controls := make(chan record.PlayControl, 4)
	o.Controls = controls
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := a.readKeys(ctx, term, buf)
			if err != nil {
				return
			}
			for _, b := range buf[:n] {
				switch b {
				case 'q', 'Q', 3, 0x1b:
					cancel()
					return
				case ' ':
					controls <- record.PlayTogglePause
				case 'n', 'm':
					controls <- record.PlayNextMark
				}
			}
		}
	}()
	err = record.Play(ctx, r, term, o)
	// A recording can leave modes on (the alternate screen, mouse reports, a hidden cursor); reset them as attach does.
	// 1047 leaves the alternate screen without restoring a saved cursor, which 1049 would do even on the normal screen.
	fmt.Fprint(term, terminalReset+"\x1b[?1047l\r\n")
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	if errors.Is(err, record.ErrNoMark) {
		return fail("--from: no mark matches %q", o.StartAtMark)
	}
	return err
}
