// Package conformance checks the translated engine in package vt against
// upstream's SIMD WebAssembly build of libghostty-vt, run in wazero as an
// oracle. Both engines are fed the same input; their screens, cursors,
// titles, formatter output, and snapshot bytes must match, and each must
// restore the other's snapshots.
//
// The oracle is testdata/ghostty-vt-simd.wasm, written by scripts/update.sh
// together with the translated engine.
package conformance
