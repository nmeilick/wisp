package startfile

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nmeilick/wisp/api"
)

// StepKind is what a step does.
type StepKind string

// Step kinds: the inputs, then the checks.
const (
	StepSend   StepKind = "send"
	StepType   StepKind = "type"
	StepPaste  StepKind = "paste"
	StepKeys   StepKind = "keys"
	StepSecret StepKind = "secret"
	StepAsk    StepKind = "ask"
	StepExpect StepKind = "expect"
	StepGone   StepKind = "gone"
	StepSettle StepKind = "settle"
	StepEnded  StepKind = "ended"
)

// Input reports whether the step types something.
func (k StepKind) Input() bool {
	switch k {
	case StepSend, StepType, StepPaste, StepKeys, StepSecret, StepAsk:
		return true
	}
	return false
}

// Pattern is text a check, a failure, or a question waits for.
type Pattern struct {
	Text  string
	Regex bool
	ICase bool
}

// Step is one step of a plan.
type Step struct {
	Kind StepKind
	// Text is what send, type, and paste type; the key text of keys as written; and for secret the variable's
	// name, empty to ask.
	Text string
	// Keys are the input batch steps of a keys step: its keys and the text between them.
	Keys []api.Step
	// Alts are what an expect waits for (its pattern and those of its or lines), or what a gone waits to leave.
	Alts []Pattern
	// Settle is how long the screen stays unchanged for a settle check.
	Settle time.Duration
	// Status is the exit status an ended check requires, when set.
	Status *int
	// Timeout is a check's deadline.
	Timeout time.Duration
	// AfterInput marks a check after an input: only what is new after it counts.
	AfterInput bool
	// Typed is what the input before the check typed, whose echo does not count.
	Typed string
	// Fails fail the check when they appear after the input: the file's and the block's failure texts, then its
	// own fail lines.
	Fails []Pattern
	// Whens are the questions that may come, each answered at most once per input.
	Whens []When
	// Origin indexes the plan's origins.
	Origin int

	ownFails []Pattern
}

// Check reports whether the step waits rather than types.
func (s Step) Check() bool { return !s.Kind.Input() }

// When is a when line and the answer under it.
type When struct {
	Pattern Pattern
	// Answer is send, type, paste, keys, secret, or ask.
	Answer     StepKind
	AnswerText string
	AnswerKeys []api.Step
	Origin     int
}

// Origin is where a step comes from: its line, and the use that put it in.
type Origin struct {
	Line    int
	Keyword Keyword
	Value   string
	// Block is the steps block it is in; empty in the started block.
	Block string
	// Parent indexes the origin of the use line that put it in; -1 for none.
	Parent int
}

// Plan is the steps of a start block put together for one id, ready to run.
type Plan struct {
	ID        string
	BlockLine int
	// Command, Dir, and Cols and Rows come from the block's settings; empty when not given.
	Command    []string
	Dir        string
	Cols, Rows int
	Steps      []Step
	Origins    []Origin
	// Secrets lists the variables secret steps and answers read.
	Secrets []string
	// Notes are what a check of the file points out, as FILE:LINE: text, though the steps run.
	Notes []string
}

// PlanError is what is wrong with a plan, at a line and through the chain of use lines that led there.
type PlanError struct {
	Path string
	Line int
	Text string
}

func (e *PlanError) Error() string { return fmt.Sprintf("%s:%d: %s", e.Path, e.Line, e.Text) }

type ctx struct {
	id     string
	params []Param
	values []string
	block  string
	parent int
	depth  int
	fails  []Pattern
	passed []Pattern
}

// maxOrigins bounds the steps and uses a plan puts together: blocks that use other blocks several times each
// would otherwise multiply into billions of steps.
const maxOrigins = 10000

// maxNotes bounds the notes of a plan: a check repeated by uses would otherwise note the same thing thousands of times.
const maxNotes = 100

// maxCompared bounds the prompt comparisons behind notes, which are advice: a plan with thousands of distinct
// prompts and checks stops comparing rather than take seconds.
const maxCompared = 1 << 16

type builder struct {
	file    *File
	steps   []Step
	origins []Origin
	notes   []string
	stack   []string
	timeout time.Duration
}

func (bd *builder) origin(it Item, c ctx) int {
	bd.origins = append(bd.origins, Origin{Line: it.Line, Keyword: it.Keyword, Value: it.Value, Block: c.block, Parent: c.parent})
	return len(bd.origins) - 1
}

func (bd *builder) fail(line, parent int, format string, args ...any) error {
	return &PlanError{Path: bd.file.Path, Line: line, Text: fmt.Sprintf(format, args...) + bd.chain(parent)}
}

func (bd *builder) note(line, parent int, format string, args ...any) {
	if len(bd.notes) >= maxNotes {
		return
	}
	bd.notes = append(bd.notes, fmt.Sprintf("%s:%d: ", bd.file.Path, line)+fmt.Sprintf(format, args...)+bd.chain(parent))
}

// chain says " (in NAME, used at line N)" for each use that led here.
func (bd *builder) chain(parent int) string {
	var b strings.Builder
	for at := parent; at >= 0; {
		o := bd.origins[at]
		fmt.Fprintf(&b, " (in %s, used at line %d)", o.Value, o.Line)
		at = o.Parent
	}
	return b.String()
}

func (bd *builder) put(block *Block, c ctx) error {
	var whens []When
	openWhen := -1
	var prev Keyword
	for k := 0; k < len(block.Items); k++ {
		it := block.Items[k]
		if it.Keyword.setting() && !it.UnderCheck {
			continue
		}
		if it.Keyword.input() || it.Keyword == KwUse {
			bd.unwatched(openWhen, c)
			openWhen, whens = -1, nil
		}
		switch it.Keyword {
		case KwWhen:
			if k+1 >= len(block.Items) {
				return bd.fail(it.Line, c.parent, "'when' must be followed by its answer: a send, type, paste, keys, secret, or ask line indented deeper than it")
			}
			next := block.Items[k+1]
			if !next.Keyword.input() {
				return bd.fail(it.Line, c.parent, "'when' must be followed by its answer, a send, type, paste, keys, secret, or ask line, not '%s'", next.Keyword)
			}
			if next.Indent <= it.Indent {
				return bd.fail(next.Line, c.parent, "the answer to the 'when' at line %d must be indented deeper than it", it.Line)
			}
			pat, err := bd.pattern(it, c)
			if err != nil {
				return err
			}
			w := When{Pattern: pat, Answer: StepKind(next.Keyword), Origin: bd.origin(it, c)}
			switch next.Keyword {
			case KwSecret:
				if w.AnswerText, err = bd.secretName(next, c); err != nil {
					return err
				}
			case KwAsk:
			default:
				if w.AnswerText, err = bd.filled(next, c); err != nil {
					return err
				}
				if next.Keyword == KwKeys {
					if w.AnswerKeys, err = bd.keysOf(next, w.AnswerText, c); err != nil {
						return err
					}
				}
			}
			bd.origin(next, c)
			whens = append(whens, w)
			// Right after an input, its pause watches for it too.
			if n := len(bd.steps); n > 0 && bd.steps[n-1].Kind.Input() {
				bd.steps[n-1].Whens = append(bd.steps[n-1].Whens, w)
				openWhen = -1
			} else {
				openWhen = w.Origin
			}
			k++
			prev = KwWhen
			continue
		case KwFail:
			pat, err := bd.pattern(it, c)
			if err != nil {
				return err
			}
			last := &bd.steps[len(bd.steps)-1]
			last.ownFails = append(last.ownFails, pat)
			continue
		case KwOr:
			if prev != KwExpect && prev != KwOr {
				return bd.fail(it.Line, c.parent, "'or' must follow an 'expect' of the same block, or another 'or'")
			}
			pat, err := bd.pattern(it, c)
			if err != nil {
				return err
			}
			last := &bd.steps[len(bd.steps)-1]
			last.Alts = append(last.Alts, pat)
		case KwUse:
			if err := bd.use(it, c); err != nil {
				return err
			}
		case KwSecret:
			name, err := bd.secretName(it, c)
			if err != nil {
				return err
			}
			bd.steps = append(bd.steps, Step{Kind: StepSecret, Text: name, Origin: bd.origin(it, c)})
		case KwAsk:
			bd.steps = append(bd.steps, Step{Kind: StepAsk, Origin: bd.origin(it, c)})
		case KwSend, KwType, KwPaste:
			text, err := bd.filled(it, c)
			if err != nil {
				return err
			}
			bd.steps = append(bd.steps, Step{Kind: StepKind(it.Keyword), Text: text, Origin: bd.origin(it, c)})
		case KwKeys:
			text, err := bd.filled(it, c)
			if err != nil {
				return err
			}
			keys, err := bd.keysOf(it, text, c)
			if err != nil {
				return err
			}
			bd.steps = append(bd.steps, Step{Kind: StepKeys, Text: text, Keys: keys, Origin: bd.origin(it, c)})
		case KwExpect, KwGone, KwSettle, KwEnded:
			s := Step{Kind: StepKind(it.Keyword), Timeout: bd.timeout, Fails: c.fails, Whens: whens,
				Origin: bd.origin(it, c)}
			if it.Timeout > 0 {
				s.Timeout = it.Timeout
			}
			switch it.Keyword {
			case KwExpect, KwGone:
				pat, err := bd.pattern(it, c)
				if err != nil {
					return err
				}
				s.Alts = []Pattern{pat}
			case KwSettle:
				s.Settle, _ = duration("settle", it.Value)
			default:
				if it.Value != "" {
					n, _ := strconv.Atoi(it.Value)
					s.Status = &n
				}
			}
			bd.steps = append(bd.steps, s)
			openWhen = -1
		}
		prev = it.Keyword
	}
	bd.unwatched(openWhen, c)
	return nil
}

func (bd *builder) unwatched(origin int, c ctx) {
	if origin < 0 {
		return
	}
	bd.note(bd.origins[origin].Line, c.parent, "no check follows this 'when' before the next input, so nothing watches for its question")
}

// secretName returns the variable a secret line reads: empty to ask.
func (bd *builder) secretName(it Item, c ctx) (string, error) {
	text, err := bd.expand(it.Value, it, c)
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", nil
	}
	if text[0] == '$' && paramName(text[1:]) {
		return text[1:], nil
	}
	return "", bd.fail(it.Line, c.parent, "'secret' takes nothing or $VARIABLE, never the password itself")
}

func (bd *builder) pattern(it Item, c ctx) (Pattern, error) {
	text, err := bd.filled(it, c)
	if err != nil {
		return Pattern{}, err
	}
	if it.Regex {
		re, err := regexp.Compile(text)
		if err != nil {
			return Pattern{}, bd.fail(it.Line, c.parent, "invalid regex '%s': %v", text, err)
		}
		if re.MatchString("") {
			return Pattern{}, bd.fail(it.Line, c.parent, "the regex '%s' matches empty text, so it holds at once", text)
		}
	}
	return Pattern{Text: text, Regex: it.Regex, ICase: it.ICase}, nil
}

// keysOf splits the text of a keys line into input batch steps: a key name of at least two characters in angle
// brackets (<Esc>, <C-c>, <Up>) is a key, and the rest is typed as text, as the start file's key notation has it. A name
// of letters, digits, and '-' that is no key is an error, so a typo is never typed.
func (bd *builder) keysOf(it Item, text string, c ctx) ([]api.Step, error) {
	steps, badKey, why := splitKeys(text)
	if why != "" {
		return nil, bd.fail(it.Line, c.parent, "invalid key '%s': %s", badKey, why)
	}
	return steps, nil
}

func splitKeys(text string) (steps []api.Step, badKey, why string) {
	run := 0
	flush := func(end int) {
		if end > run {
			steps = append(steps, api.Step{Text: text[run:end]})
		}
	}
	for i := 0; i < len(text); {
		if text[i] != '<' {
			i++
			continue
		}
		end := strings.IndexByte(text[i+1:], '>')
		if end < 0 {
			i++
			continue
		}
		inner := text[i+1 : i+1+end]
		if len(inner) < 2 || strings.ContainsAny(inner, " \t<") {
			i++
			continue
		}
		name := keyAlias(inner)
		if _, err := api.ParseKey(name); err != nil {
			if strings.Trim(inner, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") == "" {
				return nil, text[i : i+2+end], err.Error()
			}
			i++
			continue
		}
		flush(i)
		steps = append(steps, api.Step{Keys: []string{name}})
		i += end + 2
		run = i
	}
	flush(len(text))
	if len(steps) == 0 {
		return nil, text, "no keys"
	}
	return steps, "", ""
}

// keyAlias turns the start file's key names that input batches spell differently into theirs.
func keyAlias(name string) string {
	switch strings.ToLower(name) {
	case "lt":
		return "<"
	case "gt":
		return ">"
	case "pgup":
		return "pageup"
	case "pgdn", "pgdown":
		return "pagedown"
	}
	return name
}

func (bd *builder) use(it Item, c ctx) error {
	ws, err := words(it.Value)
	if err != nil {
		return bd.fail(it.Line, c.parent, "%v", err)
	}
	if len(ws) == 0 {
		return bd.fail(it.Line, c.parent, "'use' needs the name of a block")
	}
	name := ws[0]
	block := bd.file.usable(name)
	if block == nil {
		if bd.file.GroupFor(name) != nil {
			return bd.fail(it.Line, c.parent, "'use %s': that is a group, and 'use' takes a steps block or a start block", name)
		}
		return bd.fail(it.Line, c.parent, "'use %s': no steps block, and no start block with that single id", name)
	}
	if block.Problem != nil {
		return &PlanError{Path: bd.file.Path, Line: block.Problem.Line,
			Text: fmt.Sprintf("%s (in '%s', used at line %d)", block.Problem.Text, name, it.Line)}
	}
	if block.Kind == KindStart {
		for _, k := range []Keyword{KwCommand, KwDir, KwSize, KwTimeout} {
			if s, ok := block.setting(k); ok {
				return bd.fail(it.Line, c.parent, "'use %s': that start block sets '%s' (line %d), which a use would leave out", name, k, s.Line)
			}
		}
	}
	if slices.Contains(bd.stack, name) {
		return bd.fail(it.Line, c.parent, "'use' goes round: %s -> %s", strings.Join(bd.stack, " -> "), name)
	}
	if c.depth+1 > MaxDepth {
		return bd.fail(it.Line, c.parent, "blocks use blocks more than %d deep", MaxDepth)
	}
	if len(bd.origins) > maxOrigins {
		return bd.fail(it.Line, c.parent, "the uses put together more than %d steps", maxOrigins)
	}
	args := ws[1:]
	if len(args) > len(block.Params) {
		return bd.fail(it.Line, c.parent, "'%s' takes %d argument%s, not %d", name, len(block.Params), plural(len(block.Params)), len(args))
	}
	values := make([]string, len(block.Params))
	for i, p := range block.Params {
		switch {
		case i < len(args):
			if values[i], err = bd.expand(args[i], it, c); err != nil {
				return err
			}
		case p.Default != nil:
			// A default is the block's own text: %i, but no parameters.
			if values[i], err = bd.expand(*p.Default, it, ctx{id: c.id, parent: c.parent}); err != nil {
				return err
			}
		default:
			return bd.fail(it.Line, c.parent, "'%s' needs a value for its parameter '%s'", name, p.Name)
		}
	}
	inner := ctx{id: c.id, params: block.Params, values: values, block: name, parent: bd.origin(it, c), depth: c.depth + 1}
	own, passed, err := bd.failsOf(block.Items, c.passed, inner)
	if err != nil {
		return err
	}
	inner.fails, inner.passed = own, passed
	bd.stack = append(bd.stack, name)
	defer func() { bd.stack = bd.stack[:len(bd.stack)-1] }()
	return bd.put(block, inner)
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// failsOf returns the failure texts of a block's own checks and those the blocks it uses inherit: the inherited
// ones and its fail lines before its first step. Its nofail lines take texts out of its own checks only; a bare
// nofail takes out the built-in texts.
func (bd *builder) failsOf(items []Item, inherited []Pattern, c ctx) (own, passed []Pattern, err error) {
	passed = slices.Clone(inherited)
	for _, it := range items {
		if it.Keyword == KwFail && !it.UnderCheck {
			p, err := bd.pattern(it, c)
			if err != nil {
				return nil, nil, err
			}
			passed = append(passed, p)
		}
	}
	builtins := BuiltinFailures()
each:
	for i, t := range passed {
		for _, it := range items {
			if it.Keyword != KwNofail {
				continue
			}
			if it.Value == "" {
				if i < len(inherited) && !t.Regex && slices.Contains(builtins, t.Text) {
					continue each
				}
				continue
			}
			as := it
			as.Regex = t.Regex
			v, err := bd.expand(as.Value, as, c)
			if err != nil {
				return nil, nil, err
			}
			if v == t.Text {
				continue each
			}
		}
		own = append(own, t)
	}
	return own, passed, nil
}

func (bd *builder) fileFails(id string) ([]Pattern, error) {
	var builtins []Pattern
	for _, t := range BuiltinFailures() {
		builtins = append(builtins, Pattern{Text: t})
	}
	own, _, err := bd.failsOf(bd.file.Fails, builtins, ctx{id: id, parent: -1})
	return own, err
}

// filled is the expanded value of a line that needs one: a parameter may not leave it empty.
func (bd *builder) filled(it Item, c ctx) (string, error) {
	text, err := bd.expand(it.Value, it, c)
	if err != nil {
		return "", err
	}
	if text == "" {
		return "", bd.fail(it.Line, c.parent, "'%s' needs a value, and its parameters put in none", it.Keyword)
	}
	return text, nil
}

// expand puts %i or %{id}, %{param}, and %% into text; any other % stays. In a regex, what is put in matches as
// written.
func (bd *builder) expand(text string, it Item, c ctx) (string, error) {
	if !strings.Contains(text, "%") {
		if len(text) > MaxText {
			return "", bd.fail(it.Line, c.parent, "the text is longer than %d bytes", MaxText)
		}
		return text, nil
	}
	putIn := func(b *strings.Builder, v string) {
		if it.Regex {
			v = regexp.QuoteMeta(v)
		}
		b.WriteString(v)
	}
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch != '%' || i+1 == len(text) {
			out.WriteByte(ch)
			continue
		}
		switch text[i+1] {
		case 'i':
			putIn(&out, c.id)
			i++
		case '%':
			out.WriteByte('%')
			i++
		case '{':
			end := strings.IndexByte(text[i+2:], '}')
			if end < 0 {
				return "", bd.fail(it.Line, c.parent, "'%%{' has no closing '}'")
			}
			name := text[i+2 : i+2+end]
			i += 2 + end
			if name == "id" {
				putIn(&out, c.id)
				continue
			}
			k := slices.IndexFunc(c.params, func(p Param) bool { return p.Name == name })
			if k < 0 {
				where := c.block
				if where == "" {
					where = "a start block, which has none"
				}
				return "", bd.fail(it.Line, c.parent, "'%%{%s}' is no parameter of %s", name, where)
			}
			putIn(&out, c.values[k])
		default:
			out.WriteByte(ch)
		}
	}
	if out.Len() > MaxText {
		return "", bd.fail(it.Line, c.parent, "the text is longer than %d bytes", MaxText)
	}
	return out.String(), nil
}

// Plan puts together the steps of the start block for id and checks them.
func (f *File) Plan(id string) (*Plan, error) {
	b := f.StartFor(id)
	if b == nil {
		return nil, &PlanError{Path: f.Path, Text: fmt.Sprintf("no start block for '%s'", id)}
	}
	bd := &builder{file: f, timeout: DefaultTimeout}
	if b.Problem != nil {
		return nil, &PlanError{Path: f.Path, Line: b.Problem.Line, Text: b.Problem.Text}
	}
	if t, ok := b.setting(KwTimeout); ok {
		bd.timeout, _ = duration("timeout", t.Value)
	}
	c := ctx{id: id, parent: -1}
	base, err := bd.fileFails(id)
	if err != nil {
		return nil, err
	}
	if c.fails, c.passed, err = bd.failsOf(b.Items, base, c); err != nil {
		return nil, err
	}
	if single, ok := b.SingleID(); ok {
		bd.stack = append(bd.stack, single)
	}
	if err := bd.put(b, c); err != nil {
		return nil, err
	}
	p := &Plan{ID: id, BlockLine: b.Line}
	if it, ok := b.setting(KwCommand); ok {
		text, err := bd.expand(it.Value, it, c)
		if err != nil {
			return nil, err
		}
		ws, err := words(text)
		if err != nil {
			return nil, bd.fail(it.Line, -1, "%v", err)
		}
		if len(ws) == 0 {
			return nil, bd.fail(it.Line, -1, "'command' needs a program")
		}
		p.Command = ws
	}
	if it, ok := b.setting(KwDir); ok {
		if p.Dir, err = bd.expand(it.Value, it, c); err != nil {
			return nil, err
		}
	}
	if it, ok := b.setting(KwSize); ok {
		p.Cols, p.Rows, _ = sizeOf(it.Value)
	}
	if err := bd.rules(p); err != nil {
		return nil, err
	}
	return p, nil
}

// rules checks the steps as they will run and fills in what each check watches for besides its text.
func (bd *builder) rules(p *Plan) error {
	steps := bd.steps
	var secrets []string
	addSecret := func(name string) {
		if name != "" && !slices.Contains(secrets, name) {
			secrets = append(secrets, name)
		}
	}
	lastInput := -1
	// The checks inputs were typed after: the prompts of the hops, as the distinct plain texts in the order they
	// first came, how often each came, and the last prompt. Uses repeat prompts, so only distinct texts are compared.
	var promptTexts []string
	promptCount := map[string]int{}
	var lastPrompt []Pattern
	compared := 0 // text comparisons for notes, bounded by maxCompared
	for i := range steps {
		s := &steps[i]
		o := bd.origins[s.Origin]
		for _, w := range s.Whens {
			if w.Answer == StepSecret {
				addSecret(w.AnswerText)
			}
		}
		if s.Kind.Input() {
			if s.Kind == StepSecret {
				if i == 0 || steps[i-1].Kind != StepExpect {
					return bd.fail(o.Line, o.Parent, "'secret' must follow the 'expect' of its password prompt, or answer a 'when' that waits for it")
				}
				if i >= 3 && steps[i-2].Kind.Input() && !steps[i-3].Check() {
					c := bd.origins[steps[i-2].Origin]
					bd.note(c.Line, c.Parent, "no check comes before this command, which brings a password prompt: if a hop before it failed, the password would go to the host before")
				}
				addSecret(s.Text)
			}
			if i > 0 && steps[i-1].Kind == StepExpect {
				lastPrompt = steps[i-1].Alts
				for _, pt := range lastPrompt {
					if pt.Regex {
						continue
					}
					if promptCount[pt.Text] == 0 {
						promptTexts = append(promptTexts, pt.Text)
					}
					promptCount[pt.Text]++
				}
			}
			lastInput = i
			continue
		}
		s.AfterInput = lastInput >= 0
		typed := ""
		if lastInput >= 0 {
			switch steps[lastInput].Kind {
			case StepSend, StepType, StepPaste:
				typed = steps[lastInput].Text
			}
		}
		s.Typed = typed
		// The file's and the block's failure texts leave out those that are part of the typed text or of what the
		// check waits for.
		var fails []Pattern
		for _, f := range s.Fails {
			if !f.Regex && (partOf(typed, f.Text) || related(s.Alts, f.Text)) {
				continue
			}
			fails = append(fails, f)
		}
		s.Fails = append(fails, s.ownFails...)
		s.ownFails = nil
		for _, t := range s.Alts {
			if !t.Regex && partOf(typed, t.Text) && len(t.Text) < len(typed) && hop(typed) {
				bd.note(o.Line, o.Parent, "'%s' is part of the command before it ('%s'): its echo does not count, but an error that names it would meet the check; more of the prompt is safer", t.Text, typed)
			}
		}
		// An earlier hop's prompt that comes back, as when a hop failed, would meet a text that is part of it. The
		// prompt the input was typed at comes back after a command that stays.
		if s.Kind == StepExpect && len(bd.notes) < maxNotes {
			// The last prompt's own occurrences do not count as earlier.
			inLast := map[string]int{}
			if lastInput > 0 && steps[lastInput-1].Kind == StepExpect {
				for _, p := range lastPrompt {
					if !p.Regex {
						inLast[p.Text]++
					}
				}
			}
			for _, t := range s.Alts {
				if t.Regex {
					continue
				}
				for _, text := range promptTexts {
					if compared >= maxCompared {
						break
					}
					compared++
					if promptCount[text]-inLast[text] > 0 && strings.Contains(text, t.Text) {
						bd.note(o.Line, o.Parent, "'%s' is part of the earlier prompt '%s', so that prompt coming back, as when a hop fails, would meet the check: give more of the prompt, or put 'fail %s' under it", t.Text, text, text)
						break
					}
				}
			}
		}
	}
	for _, s := range steps[:max(len(steps)-1, 0)] {
		if s.Kind == StepEnded {
			o := bd.origins[s.Origin]
			return bd.fail(o.Line, o.Parent, "'ended' must be the last step: nothing can follow the end of the program")
		}
	}
	p.Steps, p.Origins, p.Secrets, p.Notes = steps, bd.origins, secrets, bd.notes
	return nil
}

func partOf(typed, text string) bool { return typed != "" && strings.Contains(typed, text) }

// hop reports whether typed runs a command that changes where input goes.
func hop(typed string) bool {
	for _, w := range strings.FieldsFunc(typed, func(r rune) bool { return strings.ContainsRune(" \t;&|", r) }) {
		switch w {
		case "ssh", "mosh", "telnet", "sudo", "su", "docker", "kubectl", "podman":
			return true
		}
	}
	return false
}

// related reports whether text is part of one of the plain alts, or one of them part of it.
func related(alts []Pattern, text string) bool {
	for _, t := range alts {
		if !t.Regex && (strings.Contains(t.Text, text) || strings.Contains(text, t.Text)) {
			return true
		}
	}
	return false
}

// PlanUse puts together the steps of block name with args, to run in a session that runs already as id (what
// "do --use" runs). The block must start with an expect of the prompt it is used at, since nothing typed
// it; a failure text on the screen before anything was typed is old, so that first check has none. A zero timeout
// means DefaultTimeout.
func (f *File) PlanUse(name string, args []string, id string, timeout time.Duration) (*Plan, error) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	bd := &builder{file: f, timeout: timeout}
	b := f.usable(name)
	if b == nil {
		return nil, &PlanError{Path: f.Path, Text: fmt.Sprintf("no steps block '%s', and no start block with that single id", name)}
	}
	if b.Problem != nil {
		return nil, &PlanError{Path: f.Path, Line: b.Problem.Line, Text: b.Problem.Text}
	}
	if b.Kind == KindStart {
		for _, k := range []Keyword{KwCommand, KwDir, KwSize, KwTimeout} {
			if st, ok := b.setting(k); ok {
				return nil, bd.fail(st.Line, -1, "'%s' sets '%s', which a session that runs already cannot take", name, k)
			}
		}
	}
	if len(args) > len(b.Params) {
		return nil, bd.fail(b.Line, -1, "'%s' takes %d argument%s, not %d", name, len(b.Params), plural(len(b.Params)), len(args))
	}
	values := make([]string, len(b.Params))
	for i, p := range b.Params {
		switch {
		case i < len(args):
			if strings.ContainsAny(args[i], "\r\n") {
				return nil, bd.fail(b.Line, -1, "the value for '%s' holds a line break", p.Name)
			}
			values[i] = args[i]
		case p.Default != nil:
			v, err := bd.expand(*p.Default, Item{Keyword: KwUse, Value: *p.Default, Line: b.Line}, ctx{id: id, parent: -1})
			if err != nil {
				return nil, err
			}
			values[i] = v
		default:
			return nil, bd.fail(b.Line, -1, "'%s' needs a value for its parameter '%s'", name, p.Name)
		}
	}
	c := ctx{id: id, params: b.Params, values: values, block: name, parent: -1}
	base, err := bd.fileFails(id)
	if err != nil {
		return nil, err
	}
	if c.fails, c.passed, err = bd.failsOf(b.Items, base, c); err != nil {
		return nil, err
	}
	bd.stack = append(bd.stack, name)
	if err := bd.put(b, c); err != nil {
		return nil, err
	}
	if len(bd.steps) == 0 || bd.steps[0].Kind != StepExpect {
		return nil, bd.fail(b.Line, -1, "'%s' must start with an 'expect' of the prompt it is used at: nothing is typed before the screen is known", name)
	}
	p := &Plan{ID: id, BlockLine: b.Line}
	if err := bd.rules(p); err != nil {
		return nil, err
	}
	p.Steps[0].Fails = nil
	return p, nil
}
