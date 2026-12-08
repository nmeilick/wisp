// Command gentypes writes zz_types.go and zz_version.go for package vt.
//
// It instantiates the translated engine, reads the engine's own description of
// its C API from ghostty_type_json (enum values, struct sizes and offsets,
// packed bit layouts, callback signatures), reads integer macros from the
// copied upstream headers, and reads upstream/VERSION. Run it from the vt
// module directory after the engine has been regenerated:
//
//	go run ./internal/gentypes
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nmeilick/wisp/vt/internal/engine"
	"github.com/nmeilick/wisp/vt/internal/offmem"
)

// exportedEnum names a C enum that package vt exposes as a Go type. Prefix is
// put in front of each value's name (the Go type name when empty); rename
// replaces individual value names.
type exportedEnum struct {
	goType string
	prefix string
	rename map[string]string
	doc    string
}

var exported = map[string]exportedEnum{
	"GhosttyOptimizeMode":                  {goType: "OptimizeMode", doc: "is the optimization mode the engine was built with."},
	"GhosttyCellSemanticContent":           {goType: "SemanticContent", doc: "is what shell integration says a cell holds."},
	"GhosttyCellWide":                      {goType: "Wide", doc: "is a cell's width class."},
	"GhosttyClipboardLocation":             {goType: "ClipboardLocation", doc: "is the clipboard a request is about."},
	"GhosttyClipboardReadResult":           {goType: "ClipboardReadResult", prefix: "ClipboardRead", doc: "answers a clipboard read request."},
	"GhosttyClipboardWriteResult":          {goType: "ClipboardWriteResult", prefix: "ClipboardWrite", doc: "answers a clipboard write request."},
	"GhosttyCursorStyle":                   {goType: "CursorStyle", doc: "is the cursor's visual shape."},
	"GhosttyColorScheme":                   {goType: "ColorScheme", doc: "is a light or dark color scheme, reported for CSI ? 996 n."},
	"GhosttyFocusEvent":                    {goType: "FocusEvent", prefix: "Focus", doc: "is a focus change reported to the program (mode 1004)."},
	"GhosttyFormatterFormat":               {goType: "Format", doc: "is the output format of a Formatter."},
	"GhosttyImageLayer":                    {goType: "ImageLayer", doc: "is where an image is drawn relative to text."},
	"GhosttyImageProtocol":                 {goType: "ImageProtocol", doc: "is the protocol an image came from."},
	"GhosttyKey":                           {goType: "Key", doc: "is a physical key, named after the W3C UI Events KeyboardEvent code values."},
	"GhosttyKeyAction":                     {goType: "KeyAction", doc: "is a key press, release, or repeat."},
	"GhosttyKittyImageCompression":         {goType: "KittyImageCompression", doc: "is how a Kitty image's data is compressed."},
	"GhosttyKittyImageFormat":              {goType: "KittyImageFormat", doc: "is the pixel format of a Kitty image."},
	"GhosttyModeReportState":               {goType: "ModeReportState", prefix: "ModeReport", doc: "is the state reported in a DECRPM reply."},
	"GhosttyMouseAction":                   {goType: "MouseAction", doc: "is a mouse press, release, or motion."},
	"GhosttyMouseButton":                   {goType: "MouseButton", doc: "is a mouse button."},
	"GhosttyMouseFormat":                   {goType: "MouseFormat", doc: "is a mouse report encoding."},
	"GhosttyMouseShape":                    {goType: "MouseShape", doc: "is a pointer shape requested with OSC 22."},
	"GhosttyMouseTrackingMode":             {goType: "MouseTracking", doc: "is a mouse tracking mode."},
	"GhosttyOptionAsAlt":                   {goType: "OptionAsAlt", rename: map[string]string{"FALSE": "OptionAsAltOff", "TRUE": "OptionAsAltBoth"}, doc: "says which macOS Option keys act as Alt."},
	"GhosttyOscTerminator":                 {goType: "OSCTerminator", doc: "is how an OSC sequence was terminated."},
	"GhosttyPasteSource":                   {goType: "PasteSource", doc: "is where pasted data comes from."},
	"GhosttyPointTag":                      {goType: "Space", doc: "is a coordinate space for grid points."},
	"GhosttyProgramStatusKind":             {goType: "ProgramStatusKind", doc: "is what a blocked program needs from the user (OSC 7501)."},
	"GhosttyProgramStatusState":            {goType: "ProgramStatusState", doc: "is what a program says it is doing (OSC 7501)."},
	"GhosttyRenderStateDirty":              {goType: "Dirty", rename: map[string]string{"FALSE": "DirtyNone"}, doc: "is how much of a render state needs redrawing."},
	"GhosttyRenderStateKittyPlacementKind": {goType: "KittyPlacementKind", doc: "is how a Kitty image placement is anchored."},
	"GhosttyRowSemanticPrompt":             {goType: "RowSemantic", doc: "is what shell integration says a row starts with."},
	"GhosttySearchScroll":                  {goType: "SearchScroll", doc: "says whether selecting a match scrolls the viewport."},
	"GhosttySearchStatus":                  {goType: "SearchStatus", doc: "is the progress of a Search."},
	"GhosttySelectionAdjust":               {goType: "SelectionAdjust", prefix: "Adjust", doc: "moves the end of a selection."},
	"GhosttySelectionGestureAutoscroll":    {goType: "Autoscroll", doc: "is the direction a drag selection scrolls."},
	"GhosttySelectionGestureBehavior":      {goType: "GestureBehavior", doc: "is what a click selects."},
	"GhosttySelectionGestureEventType":     {goType: "GestureEventType", prefix: "Gesture", doc: "is a pointer event fed to a selection gesture."},
	"GhosttySelectionOrder":                {goType: "SelectionOrder", prefix: "Order", doc: "is the direction of a selection."},
	"GhosttySemanticPromptKind":            {goType: "SemanticPromptKind", prefix: "Semantic", doc: "is the step of a command a shell integration event reports."},
	"GhosttySemanticPromptPromptKind":      {goType: "PromptKind", prefix: "Prompt", doc: "is which prompt a prompt-start event starts."},
	"GhosttySgrUnderline":                  {goType: "Underline", doc: "is an underline style."},
	"GhosttySizeReportStyle":               {goType: "SizeReportStyle", prefix: "SizeReport", doc: "is the form of a size report."},
	"GhosttyTerminalBoundary":              {goType: "Boundary", doc: "is a set of stream points where WriteUntil stops."},
	"GhosttyTerminalCompressionMode":       {goType: "CompressionMode", prefix: "Compress", doc: "is how much scrollback compression work to do."},
	"GhosttyTerminalCompressionResult":     {goType: "CompressionResult", prefix: "Compression", doc: "says whether more compression work remains."},
	"GhosttyTerminalProgressState":         {goType: "ProgressState", prefix: "Progress", doc: "is the state of an OSC 9;4 progress report."},
	"GhosttyTerminalScreen":                {goType: "Screen", doc: "is the primary or alternate screen."},
	"GhosttyTerminalStringEnd":             {goType: "StringEnd", doc: "is how a control string ended."},
	"GhosttyTerminalStringIntroducer":      {goType: "StringIntroducer", prefix: "Introducer", doc: "is how a control string started."},
	"GhosttyTerminalStringKind":            {goType: "StringKind", doc: "is the kind of a control string."},
	"GhosttyTerminalUnknownSequenceTag":    {goType: "UnknownKind", prefix: "Unknown", doc: "is the kind of an unsupported sequence."},
}

// macroGroup turns integer macros with a name prefix into exported constants.
type macroGroup struct {
	cPrefix    string
	goType     string // empty: untyped constants
	prefix     string
	underlying string // declares goType when set
	doc        string
}

var macroGroups = []macroGroup{
	{cPrefix: "GHOSTTY_MODS_", goType: "Mods", prefix: "Mod", underlying: "uint16", doc: "is a set of modifier keys."},
	{cPrefix: "GHOSTTY_KITTY_KEY_", goType: "KittyKeyFlags", prefix: "KittyKey", underlying: "uint8", doc: "is a set of Kitty keyboard protocol flags."},
	{cPrefix: "GHOSTTY_MODE_", goType: "Mode", prefix: "Mode", underlying: "uint16", doc: "is a terminal mode: the mode number in bits 0 to 14, and bit 15 set for an ANSI mode rather than a DEC private mode."},
	{cPrefix: "GHOSTTY_FORMATTER_EXTRA_", goType: "Extras", prefix: "Extra", underlying: "uint32", doc: "is a set of extra state a VT Formatter emits besides text and styles."},
	{cPrefix: "GHOSTTY_FORMATTER_EXTRAS_", goType: "Extras", prefix: "Extras"},
	{cPrefix: "GHOSTTY_STYLE_FLAG_", goType: "StyleFlags", prefix: "Style", underlying: "uint16", doc: "is a set of text attributes. Bits 8 to 10 hold the Underline style."},
	{cPrefix: "GHOSTTY_DA_CONFORMANCE_", prefix: "DAConformance"},
	{cPrefix: "GHOSTTY_DA_FEATURE_", prefix: "DAFeature"},
	{cPrefix: "GHOSTTY_DA_DEVICE_TYPE_", prefix: "DADeviceType"},
	{cPrefix: "GHOSTTY_COLOR_NAMED_", prefix: "Palette"},
	{cPrefix: "GHOSTTY_IMAGE_LAYER_MASK_", goType: "ImageLayers", prefix: "Layer", underlying: "uint32", doc: "is a set of image layers."},
}

var initialisms = map[string]string{
	"VT": "VT", "HTML": "HTML", "UTF8": "UTF8", "SGR": "SGR", "X10": "X10", "ID": "ID", "URXVT": "URXVT",
	"RGB": "RGB", "RGBA": "RGBA", "PNG": "PNG", "CSI": "CSI", "APC": "APC", "DCS": "DCS", "OSC": "OSC",
	"ESC": "ESC", "BEL": "BEL", "ST": "ST", "C1": "C1", "ANSI": "ANSI", "URI": "URI", "PWD": "PWD",
	"F1": "F1", "VT100": "VT100", "VT101": "VT101", "VT102": "VT102", "VT125": "VT125", "VT131": "VT131",
	"VT132": "VT132", "VT220": "VT220", "VT240": "VT240", "VT320": "VT320", "VT330": "VT330", "VT340": "VT340",
	"VT382": "VT382", "VT420": "VT420", "VT510": "VT510", "VT520": "VT520", "VT525": "VT525", "REGIS": "ReGIS",
	"ESC_PREFIX": "ESCPrefix",
}

// camel turns SNAKE_CASE into CamelCase, keeping known initialisms.
func camel(s string) string {
	var b strings.Builder
	for _, w := range strings.Split(s, "_") {
		if w == "" {
			continue
		}
		if v, ok := initialisms[w]; ok {
			b.WriteString(v)
			continue
		}
		b.WriteString(w[:1])
		b.WriteString(strings.ToLower(w[1:]))
	}
	return b.String()
}

// lowerFirst turns CamelCase into camelCase.
func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// snake turns field_name into FieldName.
func fieldName(s string) string { return camel(strings.ToUpper(strings.TrimPrefix(s, "_"))) }

type typeJSON struct {
	Schema         int             `json:"schema"`
	ABI            map[string]any  `json:"abi"`
	LibraryVersion string          `json:"library_version"`
	Types          map[string]cTyp `json:"types"`
}

type cTyp struct {
	Kind       string                     `json:"kind"`
	Size       int                        `json:"size"`
	Underlying string                     `json:"underlying"`
	Prefix     string                     `json:"prefix"`
	Type       string                     `json:"type"`
	Values     map[string]int64           `json:"values"`
	Fields     map[string]cField          `json:"fields"`
	Bits       map[string]cBits           `json:"bits"`
	Params     []cParam                   `json:"params"`
	Return     cParam                     `json:"return"`
	Keys       map[string]map[string]any  `json:"keys"`
	Arms       map[string]json.RawMessage `json:"arms"`
}

type cField struct {
	Offset int    `json:"offset"`
	Size   int    `json:"size"`
	Type   string `json:"type"`
}

type cBits struct {
	LSB   int                `json:"lsb"`
	Width int                `json:"width"`
	Type  string             `json:"type"`
	Kind  string             `json:"kind"`
	Arms  map[string]cPacked `json:"arms"`
}

type cPacked struct {
	Bits map[string]cBits `json:"bits"`
}

type cParam struct {
	Type string `json:"type"`
}

func main() {
	out := flag.String("out", ".", "directory of package vt")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "gentypes:", err)
		os.Exit(1)
	}
}

type env struct{ mem *offmem.Memory }

func (e env) Xmemory() engine.Memory { return e.mem }

func readTypeJSON() ([]byte, error) {
	mem, err := offmem.New(engine.MinPages, 256<<20)
	if err != nil {
		return nil, err
	}
	defer mem.Close()
	m := engine.New(env{mem})
	p := m.Xghostty_type_json()
	b := *mem.Slice()
	n := bytes.IndexByte(b[p:], 0)
	if n < 0 {
		return nil, fmt.Errorf("type json is not terminated")
	}
	return append([]byte(nil), b[p:int(p)+n]...), nil
}

func run(dir string) error {
	raw, err := readTypeJSON()
	if err != nil {
		return err
	}
	var tj typeJSON
	if err := json.Unmarshal(raw, &tj); err != nil {
		return err
	}
	if tj.Schema != 1 {
		return fmt.Errorf("type json schema %d, want 1", tj.Schema)
	}
	if ps, _ := tj.ABI["pointer_size"].(float64); ps != 4 {
		return fmt.Errorf("pointer size %v, want 4 (wasm32)", tj.ABI["pointer_size"])
	}
	known := map[string]int64{}
	for _, t := range tj.Types {
		if t.Kind == "enum" {
			for _, n := range sortedKeys(t.Values) {
				known[t.Prefix+n] = t.Values[n]
			}
		}
	}
	macros, err := readMacros(filepath.Join(dir, "upstream/include/ghostty/vt"), known)
	if err != nil {
		return err
	}
	src, err := genTypes(&tj, macros)
	if err != nil {
		return err
	}
	if err := writeGo(filepath.Join(dir, "zz_types.go"), src); err != nil {
		return err
	}
	ver, err := genVersion(filepath.Join(dir, "upstream/VERSION"), tj.LibraryVersion)
	if err != nil {
		return err
	}
	return writeGo(filepath.Join(dir, "zz_version.go"), ver)
}

func writeGo(path string, src []byte) error {
	b, err := format.Source(src)
	if err != nil {
		return fmt.Errorf("%s: %w\n%s", path, err, src)
	}
	return os.WriteFile(path, b, 0o644)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// sortedByValue orders enum value names by value, then name.
func sortedByValue(m map[string]int64) []string {
	ks := sortedKeys(m)
	sort.SliceStable(ks, func(i, j int) bool { return m[ks[i]] < m[ks[j]] })
	return ks
}

func genTypes(tj *typeJSON, macros []macro) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by internal/gentypes from ghostty_type_json. DO NOT EDIT.\n\npackage vt\n\n")
	types := tj.Types
	for _, name := range sortedKeys(types) {
		t := types[name]
		base := strings.TrimPrefix(name, "Ghostty")
		switch t.Kind {
		case "enum":
			if t.Underlying != "i32" || t.Size != 4 {
				return nil, fmt.Errorf("%s: enum of %s/%d, want i32", name, t.Underlying, t.Size)
			}
			if ex, ok := exported[name]; ok {
				genExportedEnum(&b, name, t, ex)
			} else {
				fmt.Fprintf(&b, "// %s values.\nconst (\n", name)
				for _, v := range sortedByValue(t.Values) {
					if strings.HasSuffix(v, "MAX_VALUE") {
						continue
					}
					fmt.Fprintf(&b, "\t%s%s = %d\n", lowerFirst(base), camel(v), t.Values[v])
				}
				b.WriteString(")\n\n")
			}
		case "struct", "union":
			fmt.Fprintf(&b, "// %s layout.\nconst (\n\tsz%s = %d\n", name, base, t.Size)
			for _, f := range sortedKeys(t.Fields) {
				if strings.HasPrefix(f, "_") {
					continue
				}
				fmt.Fprintf(&b, "\toff%s%s = %d\n", base, fieldName(f), t.Fields[f].Offset)
			}
			b.WriteString(")\n\n")
		case "packed":
			fmt.Fprintf(&b, "// %s bit layout.\nconst (\n", name)
			for _, f := range sortedKeys(t.Bits) {
				bf := t.Bits[f]
				fmt.Fprintf(&b, "\tbit%s%sShift = %d\n\tbit%s%sWidth = %d\n", base, fieldName(f), bf.LSB, base, fieldName(f), bf.Width)
				for _, arm := range sortedKeys(bf.Arms) {
					for _, af := range sortedKeys(bf.Arms[arm].Bits) {
						ab := bf.Arms[arm].Bits[af]
						n := base + camel(arm) + fieldName(af)
						fmt.Fprintf(&b, "\tbit%sShift = %d\n\tbit%sWidth = %d\n", n, bf.LSB+ab.LSB, n, ab.Width)
					}
				}
			}
			b.WriteString(")\n\n")
		case "callback":
			sig, err := callbackSig(types, t)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			fmt.Fprintf(&b, "// fn%s is the function-table type of %s.\ntype fn%s = %s\n\n", strings.TrimSuffix(base, "Fn"), name, strings.TrimSuffix(base, "Fn"), sig)
		}
	}
	genMacros(&b, macros)
	return b.Bytes(), nil
}

func genExportedEnum(b *bytes.Buffer, name string, t cTyp, ex exportedEnum) {
	prefix := ex.prefix
	if prefix == "" {
		prefix = ex.goType
	}
	fmt.Fprintf(b, "// %s %s\ntype %s int32\n\n// %s values.\nconst (\n", ex.goType, ex.doc, ex.goType, ex.goType)
	for _, v := range sortedByValue(t.Values) {
		if strings.HasSuffix(v, "MAX_VALUE") {
			continue
		}
		id := prefix + camel(v)
		if r, ok := ex.rename[v]; ok {
			id = r
		}
		fmt.Fprintf(b, "\t%s %s = %d\n", id, ex.goType, t.Values[v])
	}
	b.WriteString(")\n\n")
}

// wasmType lowers a C type to the Go type wasm2go uses for it. Structs and
// unions passed by value travel as pointers in the wasm32 C ABI.
func wasmType(types map[string]cTyp, typ string) (string, bool, error) {
	switch typ {
	case "void":
		return "", false, nil
	case "pointer", "bool", "u8", "i8", "u16", "i16", "u32", "i32", "usize", "isize", "opaque", "function":
		return "int32", false, nil
	case "u64", "i64":
		return "int64", false, nil
	case "f32":
		return "float32", false, nil
	case "f64":
		return "float64", false, nil
	}
	t, ok := types[typ]
	if !ok {
		return "", false, fmt.Errorf("unknown type %q", typ)
	}
	switch t.Kind {
	case "opaque", "enum", "callback":
		return "int32", false, nil
	case "alias":
		return wasmType(types, t.Type)
	case "packed":
		return wasmType(types, t.Underlying)
	case "struct", "union":
		return "int32", true, nil
	}
	return "", false, fmt.Errorf("type %q of kind %s", typ, t.Kind)
}

func callbackSig(types map[string]cTyp, t cTyp) (string, error) {
	var params []string
	ret, retAgg, err := wasmType(types, t.Return.Type)
	if err != nil {
		return "", err
	}
	if retAgg {
		params = append(params, "int32") // result pointer
		ret = ""
	}
	for _, p := range t.Params {
		w, _, err := wasmType(types, p.Type)
		if err != nil {
			return "", err
		}
		params = append(params, w)
	}
	sig := "func(" + strings.Join(params, ", ") + ")"
	if ret != "" {
		sig += " " + ret
	}
	return sig, nil
}

type macro struct {
	name  string
	value int64
	doc   string
}

var (
	reDefine  = regexp.MustCompile(`^#define\s+(GHOSTTY_[A-Z0-9_]+)\s+(.*?)\s*(?:/\*\*<\s*(.*?)\s*\*/)?$`)
	reMode    = regexp.MustCompile(`^ghostty_mode_new\((\d+),\s*(true|false)\)$`)
	reCast    = regexp.MustCompile(`^\(\w+\)`)
	reDocTags = regexp.MustCompile(`\s*@\w+.*$`)
)

// readMacros collects integer-valued GHOSTTY_ macros and their doc comments
// from the headers. known holds enum values by C name for macros that refer
// to them.
func readMacros(dir string, known map[string]int64) ([]macro, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.h"))
	if err != nil {
		return nil, err
	}
	more, _ := filepath.Glob(filepath.Join(dir, "*", "*.h"))
	files = append(files, more...)
	sort.Strings(files)
	var out []macro
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		text := strings.ReplaceAll(string(data), "\\\n", " ")
		var doc []string
		inDoc := false
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(line, "/**"):
				doc = doc[:0]
				inDoc = !strings.HasSuffix(line, "*/")
				line = strings.TrimSuffix(strings.TrimPrefix(line, "/**"), "*/")
				if l := strings.TrimSpace(line); l != "" {
					doc = append(doc, l)
				}
				continue
			case inDoc:
				if strings.HasSuffix(line, "*/") {
					inDoc = false
					line = strings.TrimSuffix(line, "*/")
				}
				if l := strings.TrimSpace(strings.TrimPrefix(line, "*")); l != "" {
					doc = append(doc, l)
				}
				continue
			}
			m := reDefine.FindStringSubmatch(line)
			if m == nil {
				if line != "" {
					doc = doc[:0]
				}
				continue
			}
			d := m[3]
			if d == "" {
				d = strings.Join(doc, " ")
			}
			doc = doc[:0]
			d = strings.TrimSpace(reDocTags.ReplaceAllString(d, ""))
			if v, ok := evalMacro(m[2], known); ok {
				known[m[1]] = v
				out = append(out, macro{name: m[1], value: v, doc: d})
			}
		}
	}
	return out, nil
}

// evalMacro evaluates the small expression language the headers use for
// integer macros: literals, casts, shifts, ors, names, and ghostty_mode_new.
func evalMacro(expr string, known map[string]int64) (int64, bool) {
	expr = strings.TrimSpace(expr)
	for {
		if c := reCast.FindString(expr); c != "" && len(c) < len(expr) {
			expr = strings.TrimSpace(expr[len(c):])
			continue
		}
		if strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") && balanced(expr[1:len(expr)-1]) {
			expr = strings.TrimSpace(expr[1 : len(expr)-1])
			continue
		}
		break
	}
	if m := reMode.FindStringSubmatch(expr); m != nil {
		v, _ := strconv.ParseInt(m[1], 10, 64)
		if m[2] == "true" {
			v |= 1 << 15
		}
		return v, true
	}
	if parts := splitTop(expr, "|"); len(parts) > 1 {
		var v int64
		for _, p := range parts {
			x, ok := evalMacro(p, known)
			if !ok {
				return 0, false
			}
			v |= x
		}
		return v, true
	}
	if parts := splitTop(expr, "<<"); len(parts) == 2 {
		a, ok1 := evalMacro(parts[0], known)
		b, ok2 := evalMacro(parts[1], known)
		return a << b, ok1 && ok2
	}
	if v, ok := known[expr]; ok {
		return v, true
	}
	lit := strings.TrimRight(expr, "uU")
	v, err := strconv.ParseInt(lit, 0, 64)
	return v, err == nil
}

func balanced(s string) bool {
	depth := 0
	for _, c := range s {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

// splitTop splits s at sep outside parentheses.
func splitTop(s, sep string) []string {
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && strings.HasPrefix(s[i:], sep) {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				i += len(sep) - 1
				start = i + 1
			}
		}
	}
	return append(parts, strings.TrimSpace(s[start:]))
}

func genMacros(b *bytes.Buffer, macros []macro) {
	for _, g := range macroGroups {
		if g.underlying != "" {
			fmt.Fprintf(b, "// %s %s\ntype %s %s\n\n", g.goType, g.doc, g.goType, g.underlying)
		}
		var lines []string
		for _, m := range macros {
			if !strings.HasPrefix(m.name, g.cPrefix) {
				continue
			}
			id := g.prefix + camel(strings.TrimPrefix(m.name, g.cPrefix))
			line := ""
			if m.doc != "" {
				line = "\t// " + id + ": " + m.doc + "\n"
			}
			if g.goType != "" {
				line += fmt.Sprintf("\t%s %s = %d\n", id, g.goType, m.value)
			} else {
				line += fmt.Sprintf("\t%s = %d\n", id, m.value)
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(b, "// Values of the %s* macros.\nconst (\n%s)\n\n", g.cPrefix, strings.Join(lines, ""))
	}
}

func genVersion(path, libVersion string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if ok {
			fields[k] = v
		}
	}
	if fields["version"] == "" || fields["commit"] == "" {
		return nil, fmt.Errorf("%s: missing version or commit", path)
	}
	if libVersion != fields["version"] {
		return nil, fmt.Errorf("engine reports version %q, upstream/VERSION says %q", libVersion, fields["version"])
	}
	return []byte(fmt.Sprintf(`// Code generated by internal/gentypes from upstream/VERSION. DO NOT EDIT.

package vt

const (
	upstreamVersion = %q
	upstreamCommit  = %q
)
`, fields["version"], fields["commit"])), nil
}
