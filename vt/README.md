# vt

`github.com/nmeilick/wisp/vt` is Ghostty's terminal engine, libghostty-vt, translated to pure Go. You write a
program's output into a `vt.Terminal` and read the screen, scrollback, cursor, modes, and styles back; the terminal
answers the program's queries through callbacks. It needs no cgo and no libc, and it builds for Linux, macOS, and
Windows on amd64 and arm64.

The engine is not a port. Upstream's C library is built to WebAssembly without SIMD, its memory is turned into an
import, and [wasm2go](https://github.com/ncruces/wasm2go) translates the module to Go. The generated code in
`internal/engine` is never edited. The Go API in this directory wraps the C API, one file per upstream header where
that fits.

## Using it

```go
t, err := vt.New(vt.Options{Cols: 120, Rows: 40, ScrollbackLines: 10000, Effects: handler})
if err != nil {
	return err
}
defer t.Close()
t.Write(output)                       // program output; replies go to handler.WritePTY
text, _ := t.Format(vt.FormatOptions{Format: vt.FormatPlain})
snap, _ := t.Snapshot()               // restore with vt.Restore(bytes.NewReader(snap), vt.RestoreOptions{})
```

The API by upstream header:

| File | Covers |
| --- | --- |
| `terminal.go` | `New`, `Options`, `Write`, `WriteUntil`, `Resize`, `Reset`, `Close`, `Err`, the terminal's data (size, cursor, title, working directory, colors, modes, scrollbar, memory usage) and options, viewport scrolling, compression, continuation |
| `effects.go` | callbacks as optional interfaces (`PTYWriter`, `Beller`, `TitleChanger`, `ClipboardWriter`, `ClipboardReader`, `SemanticPrompter`, and the rest), registered only when implemented |
| `gridref.go` | `CellAt`, `RowAt`, `ConvertPoint`, and tracked references (`Track`, `Ref`) that follow their cell through scrolling and reflow |
| `render.go` | `RenderState`: dirty tracking, row iteration (all or dirty rows), one call per row for its cells, colors, cursor, image placements |
| `formatter.go` | `Format`, `FormatTo`, and a reusable `Formatter` for plain text, VT, and HTML |
| `snapshot.go` | `Snapshot`, `WriteSnapshot`, `Restore`, and an incremental `Decoder` |
| `selection.go` | `Selection` as screen points; word, line, all, and command-output selection; adjust, order, contains; click-and-drag `Gesture` |
| `search.go` | `Search` with matches, selection of the next and previous match |
| `key.go`, `mouse.go`, `focus.go`, `paste.go` | key and mouse encoders that follow the terminal's modes, focus events, paste with safety check and bracketing |
| `unicode.go`, `color.go`, `report.go` | cell widths, color parsing and palettes, mode, size, and color scheme reports |
| `kitty.go` | Kitty graphics images and placements (unsupported by this build, see below) |
| `version.go` | `Version`, `Commit`, `BuildInfo` |

Values that come out of the engine are always copies; no slice into engine memory leaves the package. Methods that
read state without returning an error return zero values once the terminal is closed or broken; `Err` says why.

Each terminal gets a `crypto/rand` source for the engine's secrets (the freestanding build has none) and, with
`Options.Logger`, a destination for the engine's log messages.

### Kitty graphics

Upstream turns Kitty graphics off for `wasm32-freestanding`, because the feature needs a clock and that target has
none, so `BuildInfo().KittyGraphics` is false and the Kitty functions return `ErrUnsupported`. A `wasm32-wasi` build
does not compile (it requires libc). Enabling the feature needs an upstream change, such as a clock hook among the
`ghostty_sys_set` options; the Go side (`kitty.go`, `RenderState.Images`) is written and its tests skip until then.

## Versions

The package is part of the wisp module and versioned with it. `vt.Version` and `vt.Commit` name the upstream release
it translates, and `upstream/VERSION` records the tag, commit, wasm2go version, and the SHA-256 of both WebAssembly
builds.

The stored WebAssembly modules leave out upstream's DWARF sections, which hold the build directory; wasm2go takes
function names from the name section, which stays (they appear in Go stack traces of engine traps). The translated
engine's checksums in `upstream/VERSION` are the ones to compare when checking a rebuild (verified: a rebuild from
scratch in another directory produced a byte-identical `internal/engine`).

`git log -p -- vt/upstream/include` shows exactly how the C API changed between releases.

## Updating to a new upstream release

```
make vt-update V=1.0.3        # runs go run ./internal/update 1.0.3, which runs scripts/update.sh
```

The script needs Zig (the version upstream's `build.zig` asks for), curl, tar, sha256sum, git, and Go. wasm2go is
pinned in the script and runs through `go run`. It:

1. resolves the tag `vt-X.Y.Z` to a commit and downloads that commit's source into a fresh directory;
2. builds `ghostty-vt.wasm` twice with `zig build -Demit-lib-vt -Dtarget=wasm32-freestanding -Doptimize=ReleaseFast`:
   once with `-Dcpu=generic` (no SIMD, the input for wasm2go) and once with the default CPU (with SIMD, the
   conformance oracle). Each build runs under `nice -n 19` with `-j2`, and the script waits while two Zig builds
   already run on the machine;
3. rewrites the no-SIMD module to import its memory (`tools/wasmimportmem`), which also prints the minimum page count
   written to `internal/engine/zz_pages.go`;
4. translates it with `wasm2go -embed -unsafe` into `internal/engine/vt.go` and `vt.dat`, then runs `gofmt`;
5. copies the C headers to `upstream/include/`, the no-SIMD module to `upstream/ghostty-vt.wasm`, the SIMD module to
   `conformance/testdata/`, both without their DWARF debug sections (`tools/wasmstrip`), and writes `upstream/VERSION`;
6. checks that recursion in the engine is bounded (`internal/callgraph`, see below);
7. regenerates `zz_types.go` and `zz_version.go` from the engine's own `ghostty_type_json` and the headers
   (`internal/gentypes`);
8. runs the conformance tests.

Environment variables: `VT_WORK` keeps the work directory, `VT_PREBUILT=dir` skips the download and Zig builds and
takes `dir/generic/ghostty-vt.wasm`, `dir/simd/ghostty-vt.wasm`, and `dir/include`, `VT_ZIG_JOBS` and
`VT_ZIG_SLOTS` change the build throttle, and `VT_NO_CHECK=1` skips the conformance tests.

After an update, review `git diff -- vt/upstream/include` and adapt the Go file that wraps each changed header. New
enum values, struct layouts, and macros arrive through `zz_types.go`; a changed callback signature fails to compile
in `effects.go`. Each upstream release is one commit.

## Memory

Each `Terminal` runs in its own engine instance with its own linear memory, which lives outside the Go heap
(`internal/offmem`):

- The whole memory cap (`Options.MemoryCap`, default 1 GiB) is reserved as inaccessible address space when the
  terminal is created: `mmap(PROT_NONE, MAP_PRIVATE|MAP_ANON|MAP_NORESERVE)` on Linux and macOS,
  `VirtualAlloc(MEM_RESERVE)` on Windows. Pages are made usable with `mprotect` or `MEM_COMMIT` as the engine grows,
  so only memory in use counts against the commit limit, even under strict overcommit. Memory never moves and is
  never copied when it grows.
- The cap is hard. Growth past it fails the way WebAssembly specifies; the engine keeps working and drops what it
  cannot allocate. A reservation that does not fit under `RLIMIT_AS` fails when the terminal is created.
- `Close` unmaps the memory at once, without the garbage collector.
- WebAssembly memory cannot shrink. To get memory back after content shrinks (scrollback cleared or its limit
  lowered), snapshot the terminal and restore it into a new one.

Every call into the engine runs through a guard (`internal/abi`):

- Calls may nest: a callback may call the terminal's read methods. `Write` from inside a callback fails with
  `ErrReentrant`, because the engine would process the bytes in the middle of the sequence that called back. Inside
  the `io.Writer` or `io.Reader` given to a snapshot, restore, or format call, every call on the terminal fails with
  `ErrReentrant`.
- `Close` from inside a callback only marks the terminal closed; the memory is released when the outermost call
  returns, because running engine code still holds it. Later calls fail with `ErrClosed`.
- An engine trap (a bounds-check failure or an unreachable instruction, both Go panics in the translated code)
  becomes a `*TrapError`. The terminal is unusable from then on and returns that error from every call; close it and
  rebuild from a snapshot or by replaying output. A panic in a callback handler also poisons the terminal and is
  re-raised to the caller.

A `Terminal` is not safe for concurrent use; serialize access to it. It has no finalizer: a terminal that is never
closed keeps its reservation and memory for the life of the process.

## Call depth

wasm2go turns every WebAssembly call into a Go call, so recursion inside the engine is recursion on the Go stack, and
a Go stack overflow kills the process. A counter at the exported entry points would not bound recursion inside the
engine, so the question is whether the translated code recurses without bound.

`go run ./internal/callgraph` answers it for each engine version and fails the update if the answer is no. It parses
`internal/engine/vt.go`, builds the call graph (an indirect call through the function table can reach any table
function of the asserted Go signature), finds every strongly connected component, and checks whether each cycle
passes through a function that takes a frame on the engine's own stack. That stack lives in linear memory below all
data and is 128 KiB; overflowing it fails a bounds check, which is a recoverable trap. Result for 1.0.2:

| Recursive component | Smallest frame on the engine stack | Most rounds before the engine stack overflows |
| --- | --- | --- |
| Screen cursor reload and capacity growth (6 functions) | 16 bytes | 8192 |
| Semantic prompt handling | 32 bytes | 4096 |
| Size coordinate conversion | 48 bytes | 2730 |
| Page list scroll | 256 bytes | 512 |
| Screen search (3 functions) | 256 bytes | 512 |
| Screen formatter | 688 bytes | 190 |
| Terminal formatter | 3568 bytes | 36 |
| Clipboard reply trampolines (through the function table) | 16 bytes | 8192 |

The Go frames of these functions are at most about 2 KB, and those of the 8192-round components a few hundred bytes
(measured with `go tool objdump`), so the deepest possible recursion uses under about 10 MB of Go stack, far below
Go's default 1 GB limit. The remaining cycles take no engine
stack frame but close only through interface dispatch in Zig's allocator and writer wrappers (an arena allocator
calling its backing allocator, a writer adapter calling its sink); their depth is the number of wrapper objects the
code builds, not anything the input controls.

Recursion depth is therefore bounded by the engine's own stack, and no guard is added to the generated code. If a
future version adds a cycle of direct calls without an engine stack frame, the update fails and a guard (a depth
counter inserted into the functions of that cycle by post-processing) becomes necessary. A host that lowers Go's
stack limit with `debug.SetMaxStack` should keep it above 64 MB.

## Vet

wasm2go 0.4.24 emits two unreachable `return` statements in `internal/engine/vt.go`, which `go vet` reports. The
generated code is not edited, so vet the engine without that analyzer:

```
go vet -unreachable=false ./internal/engine
go vet $(go list ./... | grep -v /internal/engine)
```

## Conformance

`conformance/` runs the SIMD build in [wazero](https://wazero.io) as an oracle and compares it with the translated
engine on recorded inputs and under fuzzing. Only this package imports wazero; `vt` itself imports only the standard
library.

```
cd vt/conformance && go test ./...
```

## Layout

| Path | Contents |
| --- | --- |
| `*.go` | the Go API; `zz_types.go` and `zz_version.go` are generated |
| `internal/engine` | wasm2go output (`vt.go`, `vt.dat`, `zz_pages.go`) and `host.go` |
| `internal/offmem` | off-heap memory provider |
| `internal/abi` | call guard, scratch memory, marshalling |
| `internal/gentypes` | generator for `zz_types.go` and `zz_version.go` |
| `internal/callgraph` | the recursion check |
| `tools/wasmimportmem` | turns a module's memory into an import |
| `tools/wasmstrip` | removes a module's DWARF debug sections, which hold the build machine's paths |
| `scripts/update.sh` | the update pipeline; `internal/update` runs it for `make vt-update` |
| `upstream/` | `VERSION`, the no-SIMD module, and the C headers |
| `conformance/` | the conformance tests against the SIMD build |
