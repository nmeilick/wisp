// Package startfile reads the start file: blocks of steps that open a session somewhere and bring it to a known
// state (logging in through hops, starting a dev server, answering an installer), and groups of such sessions with
// the extensions that draw around them. It is read strictly: [Parse] keeps every problem with
// the block it is in, [File.Plan] puts a block's steps together and checks the rules that keep a run from typing
// blind, [Run] runs a plan against any wisp.Service, and [File.Group] turns a group block into an api.GroupSpec.
//
// The format: a block starts with a line at the left margin; its lines are indented, a keyword and the rest of the
// line as literal text. Quotes ("...", with \" and \\ inside, and no other backslash) keep blanks at a value's
// ends. Lines starting with # are comments.
//
//	steps jump
//	    send     ssh jump.example.com
//	    expect   me@jump:~$
//
//	start db1 db2 db*
//	    use      jump
//	    send     ssh %i.internal
//	    expect(30s) me@%i:~$
//	    fail     me@jump:~$
//
//	group dev
//	    script   bar.lua
//	    allow    type=prompt
//	    members  db1
//	    later    db*
package startfile

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nmeilick/wisp/api"
)

// Limits of the file.
const (
	// DefaultTimeout is how long a check waits unless its block or its own time says otherwise.
	DefaultTimeout = 10 * time.Second
	// MaxTimeout is the longest a check may wait.
	MaxTimeout = 10 * time.Minute
	// MaxDepth is how deep blocks may use blocks.
	MaxDepth = 8
	// MaxText bounds a value after its parameters are put in.
	MaxText = 4096
)

// BuiltinFailures are texts that fail a check when they appear after the input, unless a bare nofail turns them
// off.
func BuiltinFailures() []string {
	return []string{
		"Permission denied", "Connection refused", "Connection closed by", "Connection reset", "Connection timed out",
		"No route to host", "Network is unreachable", "Could not resolve hostname", "Name or service not known",
		"Host key verification failed", "Too many authentication failures", "Sorry, try again",
		"is not in the sudoers file", "incorrect password attempt", "Authentication failure", "command not found",
		"No such file or directory",
	}
}

// Keyword is the first word of a block's line.
type Keyword string

// Keywords.
const (
	KwSend    Keyword = "send"
	KwType    Keyword = "type"
	KwPaste   Keyword = "paste"
	KwKeys    Keyword = "keys"
	KwSecret  Keyword = "secret"
	KwAsk     Keyword = "ask"
	KwExpect  Keyword = "expect"
	KwOr      Keyword = "or"
	KwGone    Keyword = "gone"
	KwSettle  Keyword = "settle"
	KwEnded   Keyword = "ended"
	KwWhen    Keyword = "when"
	KwUse     Keyword = "use"
	KwCommand Keyword = "command"
	KwDir     Keyword = "dir"
	KwSize    Keyword = "size"
	KwTimeout Keyword = "timeout"
	KwFail    Keyword = "fail"
	KwNofail  Keyword = "nofail"
)

func keywords() []Keyword {
	return []Keyword{KwSend, KwType, KwPaste, KwKeys, KwSecret, KwAsk, KwExpect, KwOr, KwGone, KwSettle, KwEnded,
		KwWhen, KwUse, KwCommand, KwDir, KwSize, KwTimeout, KwFail, KwNofail}
}

// setting reports whether the keyword is a setting, which goes above a block's first step.
func (k Keyword) setting() bool {
	switch k {
	case KwCommand, KwDir, KwSize, KwTimeout, KwFail, KwNofail:
		return true
	}
	return false
}

// single reports whether a block gives the setting at most once.
func (k Keyword) single() bool {
	switch k {
	case KwCommand, KwDir, KwSize, KwTimeout:
		return true
	}
	return false
}

func (k Keyword) timed() bool {
	switch k {
	case KwExpect, KwGone, KwSettle, KwEnded:
		return true
	}
	return false
}

func (k Keyword) texts() bool {
	switch k {
	case KwExpect, KwOr, KwGone, KwFail, KwWhen:
		return true
	}
	return false
}

func (k Keyword) input() bool {
	switch k {
	case KwSend, KwType, KwPaste, KwKeys, KwSecret, KwAsk:
		return true
	}
	return false
}

// Item is a line of a block: a keyword, its parameters, and its value, unquoted but not expanded.
type Item struct {
	Keyword Keyword
	Value   string
	Line    int
	// Timeout is the time in a check's parentheses, as in expect(30s); zero when none.
	Timeout time.Duration
	// Regex and ICase come from (re) and (icase).
	Regex, ICase bool
	// Indent counts the blanks the line starts with: a when's answer is indented deeper than it.
	Indent int
	// UnderCheck marks a fail right under a check, for that check only.
	UnderCheck bool
}

// Param is a parameter of a steps block.
type Param struct {
	Name    string
	Default *string
}

// BlockKind is what a block is.
type BlockKind string

// Block kinds.
const (
	KindStart BlockKind = "start"
	KindSteps BlockKind = "steps"
	KindGroup BlockKind = "group"
)

// GroupBlock holds the settings of a group block.
type GroupBlock struct {
	// Scripts are the extension files, relative to the start file's folder; the first is the main one.
	Scripts []string
	// Allow holds the KEY=VALUE pairs, checked.
	Allow []string
	// Members start with the group; Later are members (and patterns) that start later.
	Members, Later []string
	// Clipboard lets the members write the clipboard.
	Clipboard bool
	// SessionSocket gives the members the server's socket (not offered: wisp has the self endpoint instead).
	SessionSocket bool
	// Requires lists features the scripts need.
	Requires []string
}

// Takes reports whether id is a member of the group: listed, or matching a later pattern.
func (g GroupBlock) Takes(id string) bool {
	if slices.Contains(g.Members, id) {
		return true
	}
	for _, m := range g.Later {
		if m == id || isPattern(m) && globMatch(m, id) {
			return true
		}
	}
	return false
}

// Block is one block of the file.
type Block struct {
	Kind BlockKind
	// Names are a start block's ids and patterns, a steps block's name, or a group's name and then its ids.
	Names []string
	// Object marks a group written as a block, "group NAME" alone with its settings under it.
	Object bool
	Group  GroupBlock
	Params []Param
	Line   int
	Items  []Item
	// Problem is the first thing wrong in the block, if anything.
	Problem *Problem
}

// SingleID returns the block's id when it is a start block naming exactly one id and no pattern.
func (b *Block) SingleID() (string, bool) {
	if b.Kind != KindStart || len(b.Names) != 1 || isPattern(b.Names[0]) {
		return "", false
	}
	return b.Names[0], true
}

// setting returns the block's last item with the keyword.
func (b *Block) setting(k Keyword) (Item, bool) {
	var found Item
	ok := false
	for _, it := range b.Items {
		if it.Keyword == k {
			found, ok = it, true
		}
	}
	return found, ok
}

// Problem is something wrong at a line of the file.
type Problem struct {
	Line int
	Text string
}

// File is a parsed start file.
type File struct {
	// Path names the file in messages.
	Path   string
	Blocks []Block
	// Stray are problems outside any block.
	Stray []Problem
	// Fails are the fail and nofail lines before the first block, for every block.
	Fails []Item
}

// StartFor returns the start block for id: the one that names it exactly, else the first whose pattern matches.
func (f *File) StartFor(id string) *Block {
	for i := range f.Blocks {
		b := &f.Blocks[i]
		if b.Kind == KindStart && slices.ContainsFunc(b.Names, func(n string) bool { return !isPattern(n) && n == id }) {
			return b
		}
	}
	for i := range f.Blocks {
		b := &f.Blocks[i]
		if b.Kind == KindStart && slices.ContainsFunc(b.Names, func(n string) bool { return isPattern(n) && globMatch(n, id) }) {
			return b
		}
	}
	return nil
}

// usable returns the block "use NAME" puts in: a steps block, or a start block with that single id.
func (f *File) usable(name string) *Block {
	for i := range f.Blocks {
		if b := &f.Blocks[i]; b.Kind == KindSteps && b.Names[0] == name {
			return b
		}
	}
	for i := range f.Blocks {
		if id, ok := f.Blocks[i].SingleID(); ok && id == name {
			return &f.Blocks[i]
		}
	}
	return nil
}

// GroupFor returns the group block named name, or nil.
func (f *File) GroupFor(name string) *Block {
	for i := range f.Blocks {
		if b := &f.Blocks[i]; b.Kind == KindGroup && b.Names[0] == name {
			return b
		}
	}
	return nil
}

// Entries lists what the file can start: the exact ids of its start blocks and the names of its groups.
func (f *File) Entries() []Entry {
	var out []Entry
	for _, b := range f.Blocks {
		switch b.Kind {
		case KindStart:
			for _, n := range b.Names {
				if !isPattern(n) {
					out = append(out, Entry{ID: n})
				}
			}
		case KindGroup:
			out = append(out, Entry{ID: b.Names[0], Group: true})
		}
	}
	return out
}

// Entry is an id or a group the file can start.
type Entry struct {
	ID    string
	Group bool
}

// Problems returns every problem of the file, in line order.
func (f *File) Problems() []Problem {
	out := slices.Clone(f.Stray)
	for _, b := range f.Blocks {
		if b.Problem != nil {
			out = append(out, *b.Problem)
		}
	}
	slices.SortStableFunc(out, func(a, b Problem) int { return a.Line - b.Line })
	return out
}

// badError is a problem found while reading a line.
type badError struct{ text string }

func (e *badError) Error() string { return e.text }

func bad(format string, args ...any) error { return &badError{text: fmt.Sprintf(format, args...)} }

// Parse reads a start file's text. Problems are kept with their block, so a broken block other than the one
// started is only a warning; Problems lists them all.
func Parse(path, text string) *File {
	f := &File{Path: path}
	var cur *Block
	var items []Item
	note := func(line int, text string) {
		if cur != nil {
			if cur.Problem == nil {
				cur.Problem = &Problem{Line: line, Text: text}
			}
		} else {
			f.Stray = append(f.Stray, Problem{Line: line, Text: text})
		}
	}
	flush := func() {
		if cur != nil {
			cur.Items = items
			f.Blocks = append(f.Blocks, *cur)
		}
		cur, items = nil, nil
	}
	body := strings.TrimPrefix(text, "\xef\xbb\xbf")
	for n, raw := range strings.Split(body, "\n") {
		number := n + 1
		line := strings.TrimRight(raw, "\r")
		trimmed := strings.Trim(line, " \t")
		if trimmed == "" || trimmed[0] == '#' {
			continue
		}
		if !utf8.ValidString(line) {
			note(number, "the line is not valid UTF-8")
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			if failWord(trimmed) {
				if cur != nil || len(f.Blocks) > 0 {
					note(number, "a 'fail' or 'nofail' at the left margin goes before the first block, for the whole file; in a block, indent it")
					continue
				}
				top := &Block{Kind: KindSteps, Names: []string{""}, Line: number}
				it, err := itemOf(top, trimmed, number)
				if err != nil {
					f.Stray = append(f.Stray, Problem{Line: number, Text: err.Error()})
					continue
				}
				f.Fails = append(f.Fails, it)
				continue
			}
			flush()
			b, err := header(trimmed, number)
			if err != nil {
				// A broken header still starts a block, so its lines do not land in the block before. A broken
				// group keeps its name, so that starting it fails rather than falling to a pattern.
				b = &Block{Kind: KindSteps, Names: []string{""}, Line: number}
				if ws, werr := words(trimmed); werr == nil && len(ws) >= 2 && ws[0] == "group" && !isPattern(ws[1]) &&
					api.CheckName(ws[1]) == nil {
					b = &Block{Kind: KindGroup, Names: ws[1:2], Line: number}
				}
				b.Problem = &Problem{Line: number, Text: err.Error()}
			}
			cur = b
			continue
		}
		if cur == nil {
			f.Stray = append(f.Stray, Problem{Line: number, Text: "an indented line must belong to a 'start' or 'steps' block"})
			continue
		}
		if cur.Kind == KindGroup {
			if !cur.Object {
				if groupSettingWord(trimmed) {
					note(number, "a one-line group has no settings under it: write 'group NAME' alone, with 'members ID...' and the other settings under it")
				} else {
					note(number, "a group lists its ids on its own line and has no steps: steps go in a start block")
				}
				continue
			}
			if err := groupSetting(&cur.Group, trimmed); err != nil {
				note(number, err.Error())
			}
			continue
		}
		it, err := itemOf(cur, trimmed, number)
		if err != nil {
			note(number, err.Error())
			continue
		}
		it.Indent = len(line) - len(strings.TrimLeft(line, " \t"))
		if why := placeProblem(items, &it); why != "" {
			note(number, why)
		}
		items = append(items, it)
	}
	flush()
	checkNames(f.Blocks)
	checkGroups(f)
	return f
}

func failWord(text string) bool {
	end := strings.IndexAny(text, " \t(")
	if end < 0 {
		end = len(text)
	}
	return text[:end] == "fail" || text[:end] == "nofail"
}

// placeProblem says what is wrong with where a setting stands: after a step, or a second time. A fail right under a
// check is that check's.
func placeProblem(earlier []Item, it *Item) string {
	if !it.Keyword.setting() {
		return ""
	}
	if it.Keyword == KwFail {
		allSettings := true
		for _, e := range earlier {
			if !e.Keyword.setting() {
				allSettings = false
				break
			}
		}
		if allSettings {
			return ""
		}
		prev := earlier[len(earlier)-1]
		under := prev.Keyword == KwExpect || prev.Keyword == KwOr || prev.Keyword == KwGone ||
			prev.Keyword == KwSettle || prev.Keyword == KwEnded || prev.Keyword == KwFail && prev.UnderCheck
		if !under {
			return "'fail' goes in one of three places: at the left margin before the first block, for the whole file; before a block's first step, for that block; or right under a check (expect, or, gone, settle, ended), for that check"
		}
		it.UnderCheck = true
		return ""
	}
	for _, e := range earlier {
		if !e.Keyword.setting() {
			return fmt.Sprintf("'%s' is a setting: move it above line %d, the block's first step", it.Keyword, e.Line)
		}
		if e.Keyword == it.Keyword && it.Keyword.single() {
			return fmt.Sprintf("'%s' is given twice, at line %d and here", it.Keyword, e.Line)
		}
	}
	return ""
}

func header(text string, line int) (*Block, error) {
	ws, err := words(text)
	if err != nil {
		return nil, err
	}
	if len(ws) == 0 {
		return nil, bad("expected 'start', 'steps', or 'group'")
	}
	switch ws[0] {
	case "start":
		if len(ws) == 1 {
			return nil, bad("'start' needs one or more ids")
		}
		for i, id := range ws[1:] {
			if why := idError(id); why != "" {
				return nil, bad("invalid id '%s': %s", id, why)
			}
			if slices.Contains(ws[1:1+i], id) {
				return nil, bad("'%s' is named twice", id)
			}
		}
		return &Block{Kind: KindStart, Names: ws[1:], Line: line}, nil
	case "steps":
		if len(ws) == 1 {
			return nil, bad("'steps' needs a name")
		}
		if err := api.CheckName(ws[1]); err != nil || isPattern(ws[1]) {
			return nil, bad("invalid steps name '%s': %v", ws[1], nameWhy(err))
		}
		var params []Param
		for _, w := range ws[2:] {
			name, def, hasDef := strings.Cut(w, "=")
			if !paramName(name) {
				return nil, bad("invalid parameter '%s': use letters, digits, and '_', not starting with a digit", name)
			}
			if name == "id" {
				return nil, bad("a parameter cannot be named 'id': %%{id} is the started id")
			}
			if slices.ContainsFunc(params, func(p Param) bool { return p.Name == name }) {
				return nil, bad("the parameter '%s' is declared twice", name)
			}
			p := Param{Name: name}
			if hasDef {
				p.Default = &def
			}
			params = append(params, p)
		}
		return &Block{Kind: KindSteps, Names: ws[1:2], Params: params, Line: line}, nil
	case "group":
		if len(ws) < 2 {
			return nil, bad("'group' needs a name: group NAME, with its settings under it, or group NAME ID... on one line")
		}
		if isPattern(ws[1]) {
			return nil, bad("invalid group name '%s': a group's name is a plain name", ws[1])
		}
		if err := api.CheckName(ws[1]); err != nil {
			return nil, bad("invalid group name '%s': %v", ws[1], err)
		}
		if len(ws) == 2 {
			return &Block{Kind: KindGroup, Names: ws[1:2], Line: line, Object: true}, nil
		}
		for i, id := range ws[2:] {
			if isPattern(id) {
				return nil, bad("'%s' is a pattern: a group names each id it starts", id)
			}
			if err := api.CheckName(id); err != nil {
				return nil, bad("invalid id '%s': %v", id, err)
			}
			if slices.Contains(ws[2:2+i], id) {
				return nil, bad("'%s' is in the group twice", id)
			}
		}
		return &Block{Kind: KindGroup, Names: ws[1:], Line: line}, nil
	}
	return nil, bad("expected 'start', 'steps', or 'group', not '%s'", ws[0])
}

func nameWhy(err error) any {
	if err == nil {
		return "a name has no * or ?"
	}
	return err
}

func groupSettingWord(text string) bool {
	end := strings.IndexAny(text, " \t")
	if end < 0 {
		end = len(text)
	}
	switch text[:end] {
	case "script", "allow", "members", "later", "session-socket", "clipboard", "requires":
		return true
	}
	return false
}

// allowKeys are the keys of a group's allow line and their values.
func allowKeys() map[string][]string {
	return map[string][]string{
		"start":     {"listed", "none"},
		"read":      {"screen", "none"},
		"type":      {"free", "keys", "prompt", "none"},
		"manage":    {"remove", "none"},
		"clipboard": {"strip", "allow"},
	}
}

func groupSetting(g *GroupBlock, text string) error {
	ws, err := words(text)
	if err != nil {
		return err
	}
	word, values := ws[0], ws[1:]
	if !groupSettingWord(word) {
		return bad("unknown group setting '%s' (script, allow, members, later, session-socket, clipboard, requires); steps go in a start block", word)
	}
	if word == "session-socket" || word == "clipboard" {
		if len(values) > 0 {
			return bad("'%s' takes no value", word)
		}
		if word == "clipboard" {
			g.Clipboard = true
		} else {
			g.SessionSocket = true
		}
		return nil
	}
	if len(values) == 0 {
		return bad("'%s' needs one or more values", word)
	}
	switch word {
	case "script":
		for _, file := range values {
			if why := scriptNameError(baseName(file)); why != "" {
				return bad("script '%s': %s; rename the file", file, why)
			}
		}
		g.Scripts = append(g.Scripts, values...)
	case "allow":
		keys := allowKeys()
		for _, pair := range values {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				return bad("allow: '%s' is not KEY=VALUE", pair)
			}
			choices, known := keys[k]
			if !known {
				return bad("allow: unknown allow key '%s' (start, read, type, manage, or clipboard)", k)
			}
			if !slices.Contains(choices, v) {
				return bad("allow: unknown value '%s' for %s (%s)", v, k, strings.Join(choices, ", "))
			}
		}
		g.Allow = append(g.Allow, values...)
	case "requires":
		if len(g.Requires)+len(values) > 16 {
			return bad("a group requires at most 16 features")
		}
		for i, feat := range values {
			if !featureName(feat) {
				return bad("requires[%d]: a feature name has 1 to 32 of a-z, 0-9, and '_'", i)
			}
		}
		g.Requires = append(g.Requires, values...)
	default:
		later := word == "later"
		for _, id := range values {
			var why string
			switch {
			case isPattern(id) && !later:
				why = "a pattern goes under 'later'"
			case isPattern(id) && strings.Contains(id, "/"):
				why = "a member's pattern has no '/'"
			default:
				why = idError(id)
			}
			if why != "" {
				return bad("invalid member '%s': %s", id, why)
			}
			if slices.Contains(g.Members, id) || slices.Contains(g.Later, id) {
				return bad("'%s' is in the group twice", id)
			}
		}
		if later {
			g.Later = append(g.Later, values...)
		} else {
			g.Members = append(g.Members, values...)
		}
	}
	return nil
}

func baseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func scriptNameError(name string) string {
	switch {
	case name == "":
		return "a script name is empty"
	case len(name) > 32:
		return "a script name is longer than 32 characters"
	}
	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return "a script name has only a-z, 0-9, '.', '_', and '-'"
		}
	}
	return ""
}

func featureName(f string) bool {
	if f == "" || len(f) > 32 {
		return false
	}
	for _, c := range []byte(f) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func paramName(name string) bool {
	if name == "" || name[0] >= '0' && name[0] <= '9' {
		return false
	}
	for _, c := range []byte(name) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func itemOf(b *Block, text string, line int) (Item, error) {
	end := strings.IndexAny(text, " \t(")
	if end < 0 {
		end = len(text)
	}
	word := text[:end]
	if word == "within" {
		return Item{}, bad("'within' is gone: put the time on the check, as in expect(30s) TEXT")
	}
	kw := Keyword(word)
	if !slices.Contains(keywords(), kw) {
		return Item{}, bad("unknown keyword '%s'", word)
	}
	rest := text[end:]
	var it Item
	if strings.HasPrefix(rest, "(") {
		closeAt := strings.IndexByte(rest, ')')
		if closeAt < 0 {
			return Item{}, bad("'%s(' has no closing ')'", word)
		}
		if err := checkParams(kw, rest[1:closeAt], &it); err != nil {
			return Item{}, err
		}
		after := rest[closeAt+1:]
		if after != "" && after[0] != ' ' && after[0] != '\t' {
			return Item{}, bad("a blank must follow '%s(%s)'", word, rest[1:closeAt])
		}
		rest = after
	}
	rest = strings.Trim(rest, " \t")
	if !it.Regex && kw.timed() {
		if g := timeGroup(rest); g != "" {
			return Item{}, bad("'%s' after a blank is text: write %s%s for how long it waits, or quote the text", g, word, g)
		}
	}
	value := rest
	if !it.Regex && kw != KwCommand && kw != KwUse {
		var err error
		if value, err = unquote(rest); err != nil {
			return Item{}, err
		}
	}
	emptyOK := kw == KwSecret || kw == KwAsk || kw == KwEnded || kw == KwNofail
	if value == "" && !emptyOK {
		return Item{}, bad("'%s' needs a value", word)
	}
	if kw == KwAsk && value != "" {
		return Item{}, bad("'ask' takes no value")
	}
	if kw == KwEnded && value != "" {
		if n, err := strconv.Atoi(value); err != nil || n < 0 || n > 255 {
			return Item{}, bad("'ended' takes nothing, or the exit status the program must end with (0 to 255), not '%s'", value)
		}
	}
	if b.Kind != KindStart {
		switch kw {
		case KwCommand, KwDir, KwSize, KwTimeout:
			return Item{}, bad("'%s' is a setting of a start block; in a steps block a check takes its own time, as in expect(30s)", word)
		}
	}
	switch kw {
	case KwSettle, KwTimeout:
		if _, err := duration(word, value); err != nil {
			return Item{}, err
		}
	case KwSize:
		if _, _, ok := sizeOf(value); !ok {
			return Item{}, bad("invalid size '%s' (expected WxH, each 1 to %d by %d)", value, api.MaxCols, api.MaxRows)
		}
	}
	it.Keyword, it.Value, it.Line = kw, value, line
	return it, nil
}

func checkParams(kw Keyword, text string, it *Item) error {
	word := string(kw)
	if !kw.timed() && !kw.texts() {
		return bad("'%s' takes no parameters", word)
	}
	for raw := range strings.SplitSeq(text, ",") {
		p := strings.Trim(raw, " \t")
		switch {
		case p == "":
			return bad("'%s(%s)' has an empty parameter", word, text)
		case p[0] >= '0' && p[0] <= '9':
			if !kw.timed() {
				if kw == KwOr {
					return bad("'or' takes no time: it waits as long as its 'expect'")
				}
				return bad("'%s' takes no time: only a check waits", word)
			}
			if it.Timeout != 0 {
				return bad("'%s(%s)' gives two times", word, text)
			}
			d, err := duration(word, p)
			if err != nil {
				return err
			}
			it.Timeout = d
		case p == "re":
			if !kw.texts() {
				return bad("'%s' takes no 're': it waits for no text", word)
			}
			if it.Regex {
				return bad("'%s(%s)' gives 're' twice", word, text)
			}
			it.Regex = true
		case p == "icase":
			if !kw.texts() {
				return bad("'%s' takes no 'icase': it waits for no text", word)
			}
			if it.ICase {
				return bad("'%s(%s)' gives 'icase' twice", word, text)
			}
			it.ICase = true
		case p[0] >= 'a' && p[0] <= 'z' || p[0] >= 'A' && p[0] <= 'Z':
			return bad("unknown parameter '%s' for '%s': a check takes how long it waits, as in expect(30s), 're' for a regex, and 'icase' for case-insensitive matching", p, word)
		default:
			return bad("invalid parameter '%s' for '%s': give how long it waits, as in expect(30s), 're', or 'icase'", p, word)
		}
	}
	return nil
}

// timeGroup returns the leading "(...)" of an unquoted value when it holds only times a check may wait.
func timeGroup(text string) string {
	if !strings.HasPrefix(text, "(") {
		return ""
	}
	closeAt := strings.IndexByte(text, ')')
	if closeAt < 0 {
		return ""
	}
	for p := range strings.SplitSeq(text[1:closeAt], ",") {
		if _, err := duration("", strings.Trim(p, " \t")); err != nil {
			return ""
		}
	}
	return text[:closeAt+1]
}

func sizeOf(text string) (int, int, bool) {
	a, b, ok := strings.Cut(text, "x")
	if !ok {
		return 0, 0, false
	}
	cols, err1 := strconv.Atoi(a)
	rows, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || cols < 1 || rows < 1 || cols > api.MaxCols || rows > api.MaxRows {
		return 0, 0, false
	}
	return cols, rows, true
}

// duration reads a time as the start file writes one: a whole number with ms, s, m, or h, such as 500ms or 30s; more than
// zero and at most MaxTimeout.
func duration(word, text string) (time.Duration, error) {
	d, ok := parseDuration(text)
	if !ok {
		return 0, bad("invalid duration '%s' for '%s' (a number with ms, s, m, or h, such as 500ms or 5s, or 0)", text, word)
	}
	if d <= 0 || d > MaxTimeout {
		return 0, bad("'%s' must be more than 0 and at most 10m", word)
	}
	return d, nil
}

func parseDuration(text string) (time.Duration, bool) {
	if text == "0" {
		return 0, true
	}
	digits := strings.IndexFunc(text, func(r rune) bool { return r < '0' || r > '9' })
	if digits <= 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(text[:digits], 10, 32)
	if err != nil {
		return 0, false
	}
	unit := map[string]time.Duration{"ms": time.Millisecond, "s": time.Second, "m": time.Minute, "h": time.Hour}[text[digits:]]
	if unit == 0 {
		return 0, false
	}
	if n > uint64(MaxTimeout/unit) {
		return MaxTimeout + 1, true // too long, said as such
	}
	return time.Duration(n) * unit, true
}

// unquote returns a value as written: one quoted string, with \" and \\, or the text.
func unquote(text string) (string, error) {
	if !strings.HasPrefix(text, `"`) {
		return text, nil
	}
	var out strings.Builder
	for i := 1; i < len(text); i++ {
		switch c := text[i]; c {
		case '\\':
			if i+1 == len(text) || text[i+1] != '"' && text[i+1] != '\\' {
				return "", badBackslash()
			}
			i++
			out.WriteByte(text[i])
		case '"':
			if i+1 != len(text) {
				return "", bad("nothing may follow the closing quote")
			}
			return out.String(), nil
		default:
			out.WriteByte(c)
		}
	}
	return "", bad("the quote is not closed")
}

func badBackslash() error {
	return bad(`inside quotes a backslash comes only before '"' or another backslash: write \\ for one`)
}

// words splits text at blanks; double quotes keep a word together, with \" and \\ inside.
func words(text string) ([]string, error) {
	var out []string
	i := 0
	for {
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i == len(text) {
			return out, nil
		}
		var w strings.Builder
		quoted := false
		for ; i < len(text); i++ {
			c := text[i]
			if quoted {
				switch c {
				case '\\':
					if i+1 == len(text) || text[i+1] != '"' && text[i+1] != '\\' {
						return nil, badBackslash()
					}
					i++
					w.WriteByte(text[i])
				case '"':
					quoted = false
				default:
					w.WriteByte(c)
				}
				continue
			}
			if c == ' ' || c == '\t' {
				break
			}
			if c == '"' {
				quoted = true
			} else {
				w.WriteByte(c)
			}
		}
		if quoted {
			return nil, bad("the quote is not closed")
		}
		out = append(out, w.String())
	}
}

// checkNames makes ids given twice, and names of steps blocks given twice, problems of the later block. Groups and
// start blocks share their names, since both are what starting takes.
func checkNames(blocks []Block) {
	for i := range blocks {
		b := &blocks[i]
		if b.Problem != nil {
			continue
		}
		for j := range blocks[:i] {
			earlier := &blocks[j]
			if earlier.Problem != nil && (earlier.Kind == KindGroup || earlier.Names[0] == "") {
				continue
			}
			if (b.Kind == KindSteps) != (earlier.Kind == KindSteps) {
				continue
			}
			for _, n := range declared(b) {
				if slices.Contains(declared(earlier), n) && b.Problem == nil {
					what := map[BlockKind]string{KindStart: "start id", KindSteps: "steps name", KindGroup: "group"}[earlier.Kind]
					b.Problem = &Problem{Line: b.Line, Text: fmt.Sprintf("'%s' is already a %s at line %d", n, what, earlier.Line)}
				}
			}
		}
	}
}

func declared(b *Block) []string {
	if b.Kind == KindStart {
		return b.Names
	}
	return b.Names[:1]
}

// checkGroups makes sure each of a group's ids has a start block and is no group.
func checkGroups(f *File) {
	for i := range f.Blocks {
		b := &f.Blocks[i]
		if b.Kind != KindGroup || b.Problem != nil {
			continue
		}
		if b.Object && len(b.Group.Members) == 0 && len(b.Group.Later) == 0 {
			b.Problem = &Problem{Line: b.Line, Text: "a group block needs members: 'members ID...' or 'later ID...' under it"}
			continue
		}
		ids := b.Names[1:]
		if b.Object {
			ids = append(slices.Clone(b.Group.Members), b.Group.Later...)
		}
		for _, id := range ids {
			if isPattern(id) {
				continue
			}
			if f.GroupFor(id) != nil {
				b.Problem = &Problem{Line: b.Line, Text: fmt.Sprintf("'%s' is a group: a group holds ids, not groups", id)}
				break
			}
			if f.StartFor(id) == nil {
				b.Problem = &Problem{Line: b.Line, Text: fmt.Sprintf("no start block for '%s'", id)}
				break
			}
		}
	}
}

func isPattern(s string) bool { return strings.ContainsAny(s, "*?") }

// idError says what is wrong with an id or a pattern of ids; empty when nothing is. A pattern takes letters, digits,
// '.', '_', '-', '/', '*', and '?'.
func idError(id string) string {
	if isPattern(id) {
		for _, c := range []byte(id) {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("._-*?/", c) >= 0) {
				return "only letters, digits, '.', '_', '-', '/', '*', and '?' are allowed"
			}
		}
		return ""
	}
	if err := api.CheckName(id); err != nil {
		return err.Error()
	}
	return ""
}

// globMatch matches a name against a pattern with * and ?: * matches any run, '/' included.
func globMatch(pattern, name string) bool {
	p, t, star, starT := 0, 0, -1, 0
	for t < len(name) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == name[t]):
			p++
			t++
		case p < len(pattern) && pattern[p] == '*':
			star, starT = p, t
			p++
		case star >= 0:
			p = star + 1
			starT++
			t = starT
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
