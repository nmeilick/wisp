// Command wasmimportmem rewrites a WebAssembly module that defines and exports
// its memory into one that imports it as env.memory with the same limits, so
// wasm2go generates a Memory interface the host implements. Only the import,
// memory, and export sections change; memory index 0 stays index 0.
//
// A defined memory starts zeroed, while an imported one is whatever the host
// supplies, so the host must hand over zeroed memory (fresh mmap and
// VirtualAlloc pages are).
//
// On success it prints the memory's minimum size in 64 KiB pages, which the
// host must provide before instantiating the module.
//
// Usage:
//
//	wasmimportmem in.wasm out.wasm
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: wasmimportmem in.wasm out.wasm")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "wasmimportmem:", err)
		os.Exit(1)
	}
}

func run(inPath, outPath string) error {
	in, err := os.ReadFile(inPath)
	if err != nil {
		return err
	}
	out, minPages, err := rewrite(in)
	if err != nil {
		return err
	}
	if err := os.WriteFile(outPath, out, 0o644); err != nil {
		return err
	}
	fmt.Println(minPages)
	return nil
}

// Section ids from the WebAssembly binary format.
const (
	secImport = 2
	secMemory = 5
	secExport = 7
)

// Import and export kinds.
const kindMemory = 2

type section struct {
	id   byte
	body []byte
}

// rewrite returns the module with its memory turned into an import, and the
// memory's minimum size in pages.
func rewrite(in []byte) ([]byte, uint32, error) {
	if len(in) < 8 || !bytes.Equal(in[:8], []byte("\x00asm\x01\x00\x00\x00")) {
		return nil, 0, errors.New("not a wasm 1.0 module")
	}
	var secs []section
	r := &reader{b: in[8:]}
	for len(r.b) > 0 && r.err == nil {
		id := r.byte()
		secs = append(secs, section{id, r.bytes(r.u32())})
	}
	if r.err != nil {
		return nil, 0, r.err
	}

	var limits []byte
	for i, s := range secs {
		if s.id != secMemory {
			continue
		}
		mr := &reader{b: s.body}
		if n := mr.u32(); n != 1 {
			return nil, 0, fmt.Errorf("module defines %d memories, want 1", n)
		}
		limits = mr.b
		secs = append(secs[:i], secs[i+1:]...)
		break
	}
	if limits == nil {
		return nil, 0, errors.New("module defines no memory (already imported?)")
	}
	lr := &reader{b: limits}
	flags := lr.byte()
	minPages := lr.u32()
	if lr.err != nil || flags > 1 {
		return nil, 0, fmt.Errorf("unsupported memory limits (flags %#x)", flags)
	}

	entry := append(append(name("env"), name("memory")...), kindMemory)
	entry = append(entry, limits...)
	addImport := func(body []byte) ([]byte, error) {
		ir := &reader{b: body}
		n := ir.u32()
		if ir.err != nil {
			return nil, ir.err
		}
		return append(append(leb(n+1), ir.b...), entry...), nil
	}

	out := append([]byte(nil), in[:8]...)
	added := false
	for _, s := range secs {
		var err error
		switch s.id {
		case secImport:
			s.body, err = addImport(s.body)
			added = true
		case secExport:
			s.body, err = dropMemoryExport(s.body)
		}
		if err != nil {
			return nil, 0, err
		}
		// The import section must precede every later known section;
		// custom sections may appear anywhere.
		if !added && s.id > secImport {
			body, _ := addImport([]byte{0})
			out = append(out, encodeSection(secImport, body)...)
			added = true
		}
		out = append(out, encodeSection(s.id, s.body)...)
	}
	return out, minPages, nil
}

// dropMemoryExport removes exports of memory 0; the host already holds an
// imported memory.
func dropMemoryExport(body []byte) ([]byte, error) {
	r := &reader{b: body}
	n := r.u32()
	var kept []byte
	var count uint32
	for i := uint32(0); i < n && r.err == nil; i++ {
		start := r.b
		r.bytes(r.u32())
		kind := r.byte()
		idx := r.u32()
		raw := start[:len(start)-len(r.b)]
		if kind == kindMemory && idx == 0 {
			continue
		}
		kept = append(kept, raw...)
		count++
	}
	if r.err != nil {
		return nil, r.err
	}
	return append(leb(count), kept...), nil
}

type reader struct {
	b   []byte
	err error
}

func (r *reader) byte() byte {
	if len(r.b) == 0 {
		r.fail()
		return 0
	}
	c := r.b[0]
	r.b = r.b[1:]
	return c
}

func (r *reader) u32() uint32 {
	var v uint32
	for s := 0; s < 35; s += 7 {
		c := r.byte()
		v |= uint32(c&0x7f) << s
		if c < 0x80 {
			return v
		}
	}
	if r.err == nil {
		r.err = errors.New("bad LEB128")
	}
	return 0
}

func (r *reader) bytes(n uint32) []byte {
	if uint32(len(r.b)) < n {
		r.fail()
		return nil
	}
	p := r.b[:n]
	r.b = r.b[n:]
	return p
}

func (r *reader) fail() {
	if r.err == nil {
		r.err = errors.New("unexpected end of input")
	}
	r.b = nil
}

func leb(v uint32) []byte {
	var out []byte
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v == 0 {
			return append(out, c)
		}
		out = append(out, c|0x80)
	}
}

func name(s string) []byte { return append(leb(uint32(len(s))), s...) }

func encodeSection(id byte, body []byte) []byte {
	return append(append([]byte{id}, leb(uint32(len(body)))...), body...)
}
