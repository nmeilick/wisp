// Command wasmstrip copies a WebAssembly module without its DWARF debug sections (custom sections named .debug_*).
// Those sections hold the build machine's file paths and most of the module's size, and nothing reads them: wasm2go
// and the conformance runtime ignore custom sections. Every other section is copied byte for byte.
//
// Usage:
//
//	wasmstrip in.wasm out.wasm
package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: wasmstrip in.wasm out.wasm")
		os.Exit(2)
	}
	in, err := os.ReadFile(os.Args[1])
	if err == nil {
		var out []byte
		if out, err = strip(in); err == nil {
			err = os.WriteFile(os.Args[2], out, 0o644)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "wasmstrip:", err)
		os.Exit(1)
	}
}

// strip returns the module without its .debug_* custom sections.
func strip(in []byte) ([]byte, error) {
	header := []byte{0, 'a', 's', 'm', 1, 0, 0, 0}
	if !bytes.HasPrefix(in, header) {
		return nil, errors.New("not a WebAssembly version 1 module")
	}
	out := append([]byte(nil), header...)
	for i := len(header); i < len(in); {
		start := i
		id := in[i]
		size, n := binary.Uvarint(in[i+1:])
		if n <= 0 || size > uint64(len(in)-(i+1+n)) {
			return nil, fmt.Errorf("section at offset %d: bad size", start)
		}
		body := in[i+1+n : i+1+n+int(size)]
		i += 1 + n + int(size)
		if id == 0 {
			nameLen, m := binary.Uvarint(body)
			if m <= 0 || nameLen > uint64(len(body)-m) {
				return nil, fmt.Errorf("custom section at offset %d: bad name", start)
			}
			if strings.HasPrefix(string(body[m:m+int(nameLen)]), ".debug_") {
				continue
			}
		}
		out = append(out, in[start:i]...)
	}
	return out, nil
}
