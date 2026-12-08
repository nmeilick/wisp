# vt conformance

It runs upstream's SIMD build
(`testdata/ghostty-vt-simd.wasm`, written by `scripts/update.sh`) in wazero as an oracle and feeds the same input to it and to
the translated engine. For each input it compares size, cursor, title, and every cell (text, width, style) of the screen,
requires byte-identical snapshots, restores each engine's snapshot in the other, and compares formatter output (plain and VT,
which covers scrollback) after the cross restore.

```sh
go test ./...                                         # corpus, chunked writes, 60 generated streams, fuzz seeds
VT_CONFORMANCE_STREAMS=3000 go test -run Random ./    # more generated streams
go test -run '^$' -fuzz FuzzEngines -fuzztime 10m ./  # coverage-guided fuzzing (slow: the engine is instrumented too)
go run ./internal/gencorpus testdata/corpus           # regenerate the recorded corpus
```
