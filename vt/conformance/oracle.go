package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/nmeilick/wisp/vt"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// Oracle is the compiled SIMD build of libghostty-vt.
type Oracle struct {
	rt wazero.Runtime
	cm wazero.CompiledModule
	l  layout
}

// layout holds the struct offsets and enum values the harness needs, read
// from the oracle's own ghostty_type_json.
type layout struct {
	resultSuccess, resultOutOfSpace                    int32
	dataCols, dataRows, dataCursorX, dataCursorY       int32
	dataTitle, optContinuation                         int32
	tagActive, cellDataWide                            int32
	optEmit, formatPlain, formatVT                     int32
	szPoint, offPointTag, offPointValue, offCoordX     uint32
	offCoordY, szGridRef, szStyle                      uint32
	offFG, offBG, offUL, offFlags, offColorTag, offVal uint32
}

type typeDesc struct {
	Kind   string           `json:"kind"`
	Size   uint32           `json:"size"`
	Values map[string]int32 `json:"values"`
	Fields map[string]struct {
		Offset uint32 `json:"offset"`
	} `json:"fields"`
}

// NewOracle compiles the oracle module.
func NewOracle(ctx context.Context, wasm []byte) (*Oracle, error) {
	rt := wazero.NewRuntime(ctx)
	cm, err := rt.CompileModule(ctx, wasm)
	if err != nil {
		rt.Close(ctx)
		return nil, err
	}
	o := &Oracle{rt: rt, cm: cm}
	if err := o.readLayout(ctx); err != nil {
		rt.Close(ctx)
		return nil, err
	}
	return o, nil
}

// Close releases the runtime and every terminal created from it.
func (o *Oracle) Close(ctx context.Context) error { return o.rt.Close(ctx) }

func (o *Oracle) readLayout(ctx context.Context) error {
	mod, err := o.rt.InstantiateModule(ctx, o.cm, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return err
	}
	defer mod.Close(ctx)
	r, err := mod.ExportedFunction("ghostty_type_json").Call(ctx)
	if err != nil {
		return err
	}
	var raw []byte
	for p := uint32(r[0]); ; p++ {
		c, ok := mod.Memory().ReadByte(p)
		if !ok {
			return errors.New("type json runs past memory")
		}
		if c == 0 {
			break
		}
		raw = append(raw, c)
	}
	var tj struct {
		Types map[string]typeDesc `json:"types"`
	}
	if err := json.Unmarshal(raw, &tj); err != nil {
		return err
	}
	ty := func(name string) typeDesc {
		t, ok := tj.Types[name]
		if !ok {
			err = fmt.Errorf("type json lacks %s", name)
		}
		return t
	}
	val := func(typ, name string) int32 {
		v, ok := ty(typ).Values[name]
		if !ok && err == nil {
			err = fmt.Errorf("type json lacks %s.%s", typ, name)
		}
		return v
	}
	off := func(typ, field string) uint32 {
		f, ok := ty(typ).Fields[field]
		if !ok && err == nil {
			err = fmt.Errorf("type json lacks %s.%s", typ, field)
		}
		return f.Offset
	}
	o.l = layout{
		resultSuccess:    val("GhosttyResult", "SUCCESS"),
		resultOutOfSpace: val("GhosttyResult", "OUT_OF_SPACE"),
		dataCols:         val("GhosttyTerminalData", "COLS"),
		dataRows:         val("GhosttyTerminalData", "ROWS"),
		dataCursorX:      val("GhosttyTerminalData", "CURSOR_X"),
		dataCursorY:      val("GhosttyTerminalData", "CURSOR_Y"),
		dataTitle:        val("GhosttyTerminalData", "TITLE"),
		optContinuation:  val("GhosttyTerminalOption", "CONTINUATION_MAX_BYTES"),
		tagActive:        val("GhosttyPointTag", "ACTIVE"),
		cellDataWide:     val("GhosttyCellData", "WIDE"),
		optEmit:          val("GhosttyFormatterOption", "EMIT"),
		formatPlain:      val("GhosttyFormatterFormat", "PLAIN"),
		formatVT:         val("GhosttyFormatterFormat", "VT"),
		szPoint:          ty("GhosttyPoint").Size,
		offPointTag:      off("GhosttyPoint", "tag"),
		offPointValue:    off("GhosttyPoint", "value") + off("GhosttyPointValue", "coordinate"),
		offCoordX:        off("GhosttyPointCoordinate", "x"),
		offCoordY:        off("GhosttyPointCoordinate", "y"),
		szGridRef:        ty("GhosttyGridRef").Size,
		szStyle:          ty("GhosttyStyle").Size,
		offFG:            off("GhosttyStyle", "fg_color"),
		offBG:            off("GhosttyStyle", "bg_color"),
		offUL:            off("GhosttyStyle", "underline_color"),
		offFlags:         off("GhosttyStyle", "flags"),
		offColorTag:      off("GhosttyStyleColor", "tag"),
		offVal:           off("GhosttyStyleColor", "value"),
	}
	return err
}

// OracleTerminal is one terminal inside its own instance of the oracle.
type OracleTerminal struct {
	ctx context.Context
	o   *Oracle
	mod api.Module
	mem api.Memory
	h   uint32
	tmp uint32 // 256-byte area for out-parameters
}

func (o *Oracle) instance(ctx context.Context) (*OracleTerminal, error) {
	mod, err := o.rt.InstantiateModule(ctx, o.cm, wazero.NewModuleConfig().WithName(""))
	if err != nil {
		return nil, err
	}
	t := &OracleTerminal{ctx: ctx, o: o, mod: mod, mem: mod.Memory()}
	if t.tmp, err = t.alloc(256); err != nil {
		mod.Close(ctx)
		return nil, err
	}
	return t, nil
}

// NewTerminal creates a cols x rows terminal with continuation tracking set
// to continuation bytes (zero leaves it off).
func (o *Oracle) NewTerminal(ctx context.Context, cols, rows uint16, continuation uint32) (*OracleTerminal, error) {
	t, err := o.instance(ctx)
	if err != nil {
		return nil, err
	}
	if err := t.check("ghostty_terminal_new", 0, uint64(t.tmp), uint64(cols), uint64(rows)); err != nil {
		t.Close()
		return nil, err
	}
	t.h = t.u32(t.tmp)
	if continuation > 0 {
		t.put32(t.tmp, continuation)
		if err := t.check("ghostty_terminal_set", uint64(t.h), uint64(t.o.l.optContinuation), uint64(t.tmp)); err != nil {
			t.Close()
			return nil, err
		}
	}
	return t, nil
}

// Restore decodes a snapshot into a terminal in a fresh oracle instance.
func (o *Oracle) Restore(ctx context.Context, snap []byte) (*OracleTerminal, error) {
	t, err := o.instance(ctx)
	if err != nil {
		return nil, err
	}
	p, err := t.alloc(uint32(len(snap)) + 1)
	if err == nil {
		t.mem.Write(p, snap)
		err = t.check("ghostty_snapshot_decoder_new_buf", 0, uint64(t.tmp), uint64(p), uint64(len(snap)))
	}
	if err == nil {
		dec := t.u32(t.tmp)
		err = t.check("ghostty_snapshot_decoder_decode", uint64(dec), uint64(t.tmp+4))
		t.call("ghostty_snapshot_decoder_free", uint64(dec))
		t.h = t.u32(t.tmp + 4)
	}
	if err != nil {
		t.Close()
		return nil, err
	}
	return t, nil
}

// Close releases the instance.
func (t *OracleTerminal) Close() error { return t.mod.Close(t.ctx) }

func (t *OracleTerminal) call(name string, args ...uint64) uint64 {
	r, err := t.mod.ExportedFunction(name).Call(t.ctx, args...)
	if err != nil {
		panic(fmt.Sprintf("oracle %s: %v", name, err))
	}
	if len(r) == 0 {
		return 0
	}
	return r[0]
}

func (t *OracleTerminal) check(name string, args ...uint64) error {
	if r := int32(t.call(name, args...)); r != t.o.l.resultSuccess {
		return fmt.Errorf("oracle %s: result %d", name, r)
	}
	return nil
}

func (t *OracleTerminal) alloc(n uint32) (uint32, error) {
	p := uint32(t.call("ghostty_wasm_alloc", uint64(n)))
	if p == 0 {
		return 0, errors.New("oracle: out of memory")
	}
	return p, nil
}

func (t *OracleTerminal) u32(p uint32) uint32 { v, _ := t.mem.ReadUint32Le(p); return v }
func (t *OracleTerminal) u16(p uint32) uint16 { v, _ := t.mem.ReadUint16Le(p); return v }
func (t *OracleTerminal) u8(p uint32) uint8   { v, _ := t.mem.ReadByte(p); return v }
func (t *OracleTerminal) put32(p, v uint32)   { t.mem.WriteUint32Le(p, v) }

func (t *OracleTerminal) read(p, n uint32) []byte {
	b, ok := t.mem.Read(p, n)
	if !ok {
		panic("oracle: read outside memory")
	}
	return append([]byte(nil), b...)
}

// Write feeds data to the terminal.
func (t *OracleTerminal) Write(data []byte) error {
	const chunk = 64 << 10
	p, err := t.alloc(chunk)
	if err != nil {
		return err
	}
	defer t.call("ghostty_wasm_free", uint64(p), chunk)
	for len(data) > 0 {
		n := min(len(data), chunk)
		t.mem.Write(p, data[:n])
		t.call("ghostty_terminal_vt_write", uint64(t.h), uint64(p), uint64(n))
		data = data[n:]
	}
	return nil
}

func (t *OracleTerminal) getU16(key int32) uint16 {
	if t.check("ghostty_terminal_get", uint64(t.h), uint64(key), uint64(t.tmp)) != nil {
		return 0
	}
	return t.u16(t.tmp)
}

// Size returns the size in cells.
func (t *OracleTerminal) Size() (cols, rows uint16) {
	return t.getU16(t.o.l.dataCols), t.getU16(t.o.l.dataRows)
}

// Cursor returns the cursor position in the active area.
func (t *OracleTerminal) Cursor() (x, y uint16) {
	return t.getU16(t.o.l.dataCursorX), t.getU16(t.o.l.dataCursorY)
}

// Title returns the terminal title.
func (t *OracleTerminal) Title() string {
	if t.check("ghostty_terminal_get", uint64(t.h), uint64(t.o.l.dataTitle), uint64(t.tmp)) != nil {
		return ""
	}
	return string(t.read(t.u32(t.tmp), t.u32(t.tmp+4)))
}

// Cell is the part of a cell both engines are compared on.
type Cell struct {
	Text  string
	Wide  vt.Wide
	Style vt.Style
}

func (t *OracleTerminal) color(p uint32) vt.Color {
	c := vt.Color{Kind: vt.ColorKind(t.u8(p + t.o.l.offColorTag))}
	v := p + t.o.l.offVal
	switch c.Kind {
	case vt.ColorPalette:
		c.Index = t.u8(v)
	case vt.ColorRGB:
		c.RGB = vt.RGB{R: t.u8(v), G: t.u8(v + 1), B: t.u8(v + 2)}
	}
	return c
}

// Cells returns the active area, row by row.
func (t *OracleTerminal) Cells() ([][]Cell, error) {
	l := t.o.l
	cols, rows := t.Size()
	pt := t.tmp + 16
	gr := pt + l.szPoint
	style := gr + l.szGridRef
	out := style + l.szStyle
	cps := out + 8
	const maxCP = 16
	grid := make([][]Cell, rows)
	for y := range rows {
		grid[y] = make([]Cell, cols)
		for x := range cols {
			t.mem.Write(pt, make([]byte, l.szPoint))
			t.put32(pt+l.offPointTag, uint32(l.tagActive))
			t.mem.WriteUint16Le(pt+l.offPointValue+l.offCoordX, x)
			t.put32(pt+l.offPointValue+l.offCoordY, uint32(y))
			if err := t.check("ghostty_terminal_grid_ref", uint64(t.h), uint64(pt), uint64(gr)); err != nil {
				return nil, err
			}
			var c Cell
			if err := t.check("ghostty_grid_ref_style", uint64(gr), uint64(style)); err != nil {
				return nil, err
			}
			c.Style = vt.Style{
				FG:             t.color(style + l.offFG),
				BG:             t.color(style + l.offBG),
				UnderlineColor: t.color(style + l.offUL),
				Flags:          vt.StyleFlags(t.u16(style + l.offFlags)),
			}
			if err := t.check("ghostty_grid_ref_cell", uint64(gr), uint64(out)); err != nil {
				return nil, err
			}
			raw, _ := t.mem.ReadUint64Le(out)
			if err := t.check("ghostty_cell_get", raw, uint64(l.cellDataWide), uint64(out)); err != nil {
				return nil, err
			}
			c.Wide = vt.Wide(t.u32(out))
			if r := int32(t.call("ghostty_grid_ref_graphemes", uint64(gr), uint64(cps), maxCP, uint64(out))); r != l.resultSuccess {
				return nil, fmt.Errorf("oracle ghostty_grid_ref_graphemes: result %d", r)
			}
			var b []byte
			for i := range t.u32(out) {
				b = utf8.AppendRune(b, rune(t.u32(cps+4*i)))
			}
			c.Text = string(b)
			grid[y][x] = c
		}
	}
	return grid, nil
}

// Format returns the whole terminal formatted as plain text or VT.
func (t *OracleTerminal) Format(vtFormat bool) (string, error) {
	l := t.o.l
	if err := t.check("ghostty_formatter_terminal_new", 0, uint64(t.tmp), uint64(t.h)); err != nil {
		return "", err
	}
	f := t.u32(t.tmp)
	defer t.call("ghostty_formatter_free", uint64(f))
	if vtFormat {
		t.put32(t.tmp, uint32(l.formatVT))
		if err := t.check("ghostty_formatter_set", uint64(f), uint64(l.optEmit), uint64(t.tmp)); err != nil {
			return "", err
		}
	}
	if err := t.check("ghostty_formatter_format_alloc", uint64(f), 0, uint64(t.tmp), uint64(t.tmp+4)); err != nil {
		return "", err
	}
	p, n := t.u32(t.tmp), t.u32(t.tmp+4)
	s := string(t.read(p, n))
	t.call("ghostty_free", 0, uint64(p), uint64(n))
	return s, nil
}

// Snapshot encodes the terminal.
func (t *OracleTerminal) Snapshot() ([]byte, error) {
	if err := t.check("ghostty_snapshot_encode_alloc", uint64(t.h), 0, uint64(t.tmp), uint64(t.tmp+4)); err != nil {
		return nil, err
	}
	p, n := t.u32(t.tmp), t.u32(t.tmp+4)
	b := t.read(p, n)
	t.call("ghostty_free", 0, uint64(p), uint64(n))
	return b, nil
}

// VTCells reads the active area of a translated-engine terminal in the same
// form as OracleTerminal.Cells.
func VTCells(t *vt.Terminal) ([][]Cell, error) {
	cols, rows := t.Size()
	grid := make([][]Cell, rows)
	for y := range rows {
		grid[y] = make([]Cell, cols)
		for x := range cols {
			c, err := t.CellAt(vt.Point{Space: vt.SpaceActive, X: x, Y: uint32(y)})
			if err != nil {
				return nil, err
			}
			grid[y][x] = Cell{Text: c.Text, Wide: c.Wide, Style: c.Style}
		}
	}
	return grid, nil
}
