# wisp

wisp runs programs in headless terminals and lets scripts drive them: send keys, pastes, and mouse events, block on
screen conditions, and read the screen back as text, styled text, HTML, a cell grid, or PNG. A real terminal can attach
to any session and detach again while the program keeps running.

It is built for coding agents, end-to-end tests, and automation of anything that needs a TTY. wisp is a single Go binary
without cgo, and the same packages can be embedded in another Go program. Terminal emulation is Ghostty's VT core
translated to pure Go, so programs see an xterm-compatible terminal that answers cursor, color, and mode queries.

```console
$ id=$(wisp run vim notes.txt)                                 # start vim in a new session
$ wisp wait $id --match notes.txt                              # block until vim shows the file name
met match#0 _sccy6if2ittl2at65 seq=6 input_seq=0 hit_seq=-
$ wisp key $id i 'Hello from wisp' '<Esc>' ':wq<Enter>'        # type a line, save, and quit
$ wisp wait $id --ended                                        # block until vim exits
met ended#0 _sccy6if2ittl2at65 seq=11 input_seq=1 hit_seq=- exit=0
$ wisp remove $id                                              # drop the ended session
$ cat notes.txt
Hello from wisp
```

## Install

Download the archive for your platform from the [releases page](https://github.com/nmeilick/wisp/releases), unpack it,
and put `wisp` on your `PATH`. Archives exist for Linux, macOS, and Windows on amd64 and arm64, in two builds that
differ only in the fonts embedded for PNG rendering:

| Archive | Fonts |
| --- | --- |
| `wisp-<version>-<os>-<arch>` | GNU Unifont, color emoji, JetBrains Mono |
| `wisp-<version>-<os>-<arch>-full` | adds JuliaMono, Symbols Nerd Font Mono, and Noto Sans Mono CJK SC (about 22 MB more) |

Each release lists checksums in `SHA256SUMS` and carries GitHub build provenance attestations
(`gh attestation verify <archive> --repo nmeilick/wisp`). `wisp version` reports the version and the font pack.

With Go 1.27 or later:

```sh
CGO_ENABLED=0 go install github.com/nmeilick/wisp/cmd/wisp@latest
```

Keep `CGO_ENABLED=0`, or the network code links against libc. `go install` builds the default font pack (GNU Unifont
and color emoji); add `-tags wisp_fonts_medium` or `-tags wisp_fonts_full` for the packs above. Box drawing, blocks,
braille, and Powerline symbols are drawn without fonts, and font files given by path (TrueType, OpenType, BDF, PCF, and
others) work in every build.

From a checkout, `make build` writes `bin/wisp`, and `make dist VERSION=v1.2.3` builds the release archives into
`dist/`.

## Architecture in brief

The first command that needs a server starts one in the background, as a detached copy of the same binary. Each session
runs in its own holder process, which owns the program, its PTY, and the terminal engine. A server crash ends no
session: the next server discovers the holders and adopts them. `wisp daemon stop` ends the sessions too unless given
`--keep`. On Linux and macOS, `wisp sessions upgrade` moves running holders to a new binary without restarting their
programs.

Session contents stay in memory. wisp writes to disk only for recordings and, with `persist` enabled, to keep ended
sessions across server restarts. [docs/architecture.md](docs/architecture.md) has the details.

## Usage

| Command | What it does |
| --- | --- |
| `wisp` | In a terminal, open the launcher: browse, attach, stop, and remove sessions, or start a shell. |
| `wisp run [-n NAME] [-s WxH] <cmd...>` | Start a session and print its id; with conditions, also wait for them. |
| `wisp list` | List sessions with id, name, state, age, and command. |
| `wisp status <session>` | Print one session's full status. |
| `wisp stop <session>...` | End the programs; the sessions remain until removed. |
| `wisp remove <session>...` | Drop ended sessions; `-f` stops running ones first. |
| `wisp respawn <session>` | Restart an ended session's program in the same session. |
| `wisp rename <session> <name>` | Rename a session. |
| `wisp key <session> <keys...>` | Send keys in vim notation: `<Enter>`, `<Esc>`, `<C-c>`, `<Up>`, `<F5>`. |
| `wisp type <session> <text>` | Send text verbatim. |
| `wisp paste <session> <text>` | Paste text, bracketed when the program enables it. |
| `wisp do <session> <steps...>` | Run input, mouse, resize, and wait steps in order, with guards. |
| `wisp wait <session> <conditions>` | Block until conditions hold, a `--fail` condition matches, or the timeout expires. |
| `wisp view <session>` | Print the screen or history as plain text, VT, HTML, a cell grid, or PNG. |
| `wisp png <session> <file.png>` | Render the screen to PNG. |
| `wisp attach [<session> \| -]` | Attach this terminal; `-` reattaches the session detached from last. |
| `wisp commands <session>` | List shell commands with output and exit codes, from OSC 133 marks or inferred. |
| `wisp alert add <session> NAME=TEXT` | Report every line that comes to show a text or regex. |
| `wisp events` | Stream lifecycle events, bells, alerts, finished commands, and recordings. |
| `wisp record start <session> [FILE]` | Record to asciicast v2 or wisp's trace format. |
| `wisp play FILE` | Replay a recording with escape sequences filtered. |
| `wisp sweep <session> -s SIZES` | Resize through many sizes and report layout breakpoints. |
| `wisp start` | Open sessions from a start file and bring them to a known state, such as multi-hop logins. |
| `wisp group ...` | Manage groups of sessions and their topics. |
| `wisp web` | Open the web dashboard, already logged in. |
| `wisp remote add ...` | Register a remote server by name. |
| `wisp daemon run\|start\|status\|stop` | Manage the background server. |
| `wisp config init\|edit\|show\|validate` | Manage the config file. |
| `wisp help [command \| topic]` | Help for a command, or a topic: `conditions`, `config`, `env`, `agent`. |

A `<session>` is its id, its number, its name, or `GROUP/MEMBER`; commands that take several sessions also accept `*`
and `?` patterns. Durations need a unit (`500ms`, `5s`, `2m`, `1h`, `7d`). [docs/cli.md](docs/cli.md) documents every
flag.

### Waiting instead of sleeping

Programs redraw asynchronously, so read the screen only after waiting for the state you expect. `wait`, `run`, and `do`
share one condition language:

- `-m TEXT`, `--gone TEXT`, and `--fail TEXT` match logical (unwrapped) lines; `--regex` makes the text an RE2 pattern
  and `--icase` ignores case.
- `-e` (program ended), `--settled DUR` (changed, then unchanged for DUR), `-i DUR` (unchanged for DUR).
- `--prompt` and `--command-ended` need a shell that emits OSC 133 marks.
- `--hidden-input` holds while the program reads without echo, as at a password prompt.
- `--after-input` counts only what changed after the latest input; `-t DUR` sets the timeout.

`wisp help conditions` lists the rest. `do` sends consecutive input steps as one batch; a wait right after input counts
only what is new since that input, and the echo of the typed command does not match:

```sh
wisp run -n sh -- bash
wisp do sh -s 'echo hello' -k '<Enter>' -m hello -t 10s
```

Guards refuse a batch before its first byte, with exit code 5: `--unless-attached` while a person holds the session, and
`--secret VAR` unless the program reads hidden input.

### Viewing and attaching

```sh
wisp view sh -s                   # screen plus history as plain text
wisp png sh shot.png              # rendered screenshot
wisp attach sh                    # Ctrl-Q opens the menu, d detaches
```

Attach draws the session from wisp's own copy of the screen, with a menu, an optional status bar, and boxes that
`run --over` opens on top of a session. Any number of clients can view a session; one at a time writes to it.

### Recordings

`wisp record start` writes asciicast v2 or wisp's trace format, with marks and rotation. `wisp play` filters out
queries, clipboard writes, and other control strings, so an untrusted recording cannot inject input into your terminal.
With `--input`, recordings also keep what was typed: lines that look like secrets are masked on playback, and
`--secrets seal` encrypts them to a key from `wisp record keygen`.

### Groups and extensions

`wisp run --group NAME` makes sessions members of a group, which `wisp attach --group NAME` shows in one view.
Controllers and the view exchange messages through the group's topics. The view runs Lua extensions in a sandbox with
time and memory budgets; see [docs/extensions.md](docs/extensions.md).

### Web dashboard and network access

`wisp web` opens a browser dashboard with a live preview of every session, logged in through a single-use code that
never appears in a URL or on a command line. Its listener binds to 127.0.0.1.

`wisp daemon run --listen ADDR` serves the API and the dashboard over TCP. Network listeners require a credential
(unless `--no-auth`) and use TLS 1.3 on any non-loopback address. Without `--cert` and `--key`, the server generates a
self-signed certificate and logs its pin for `wisp remote add --pin`. Locked sessions grant access per token, with the
roles watch, suggest, operate, and own. See [daemon run](docs/cli.md#daemon-run), [token](docs/cli.md#token), and
[remote](docs/cli.md#remote).

### Coding agents

wisp contains no AI, but it supports agents driving sessions alongside people: a person can pause an agent, agent
input yields while a person types, and agents can propose input that only a person sends. `wisp help agent` prints a
skill file for agents; for Claude Code:

```sh
mkdir -p ~/.claude/skills/wisp && wisp help agent > ~/.claude/skills/wisp/SKILL.md
```

## Configuration

The config file is `~/.config/wisp/config.toml` (`%APPDATA%\wisp\config.toml` on Windows). `wisp config init` writes a
template with every setting commented out; `wisp config validate` checks it.

```toml
[run]
size = "160x48"
detached_idle = "30m"          # stop sessions after 30 minutes without an attached client

[alerts]
approve = "Do you want to proceed?"

[attach]
key = "^A"                     # menu key instead of Ctrl-Q

[daemon]
persist = true                 # keep ended sessions across server restarts
```

`wisp help config` and `wisp help env` list every setting and environment variable.

## Exit codes

| Code | Meaning |
| --- | --- |
| 0 | Success, or the condition was met. |
| 1 | Runtime error, or a `--fail` condition matched. Message on stderr. |
| 2 | Invalid arguments. |
| 3 | Timeout. |
| 4 | The session ended or was removed before the condition held. |
| 5 | A guard refused the input; nothing was sent. |
| 128+N | Interrupted by signal N. |

`wisp attach` exits with the program's exit code when the program ends.

## Platforms

wisp builds for Linux, macOS, and Windows on amd64 and arm64. The test suites run on Linux, macOS, and Windows 11.

| Platform | Notes |
| --- | --- |
| Linux | Full support. A systemd unit that runs the server needs `KillMode=process`, or stopping the unit kills every holder. |
| macOS | Full support. Unix socket paths are limited to 104 bytes, so keep `--socket` paths short. |
| Windows | Sessions run in ConPTY, which cannot report echo or the foreground process: `--hidden-input` and `--foreground` are unavailable, and `--secret` needs `--any-input`. Holders cannot upgrade in place. |

[docs/cli.md](docs/cli.md) and [docs/architecture.md](docs/architecture.md) cover the remaining differences.

## Go library

A host program calls `wisp.Main()` first in `main`, then runs a manager in-process or connects to the shared one with
`service.Ensure`. Every backend (in-process, holder-backed, or remote through package `client`) implements the same
`wisp.Service` and `wisp.Session` interfaces, and package `wisptest` provides an in-memory fake for unit tests. See
[docs/embedding.md](docs/embedding.md).

## Documentation

| Document | What it covers |
| --- | --- |
| [docs/cli.md](docs/cli.md) | commands, flags, exit codes, environment variables, config file |
| [docs/api.md](docs/api.md) | the HTTP and WebSocket API: resources, stream frames, errors, authorization, limits |
| [docs/extensions.md](docs/extensions.md) | Lua extensions for the drawn view |
| [docs/embedding.md](docs/embedding.md) | embedding wisp in a Go program |
| [docs/architecture.md](docs/architecture.md) | design: engine, holders, adoption, upgrades, security |
| [vt/README.md](vt/README.md) | the terminal engine, Ghostty's libghostty-vt translated to pure Go |
| [webui/README.md](webui/README.md) | the web dashboard |

## Development

```sh
make build         # build bin/wisp
make test          # unit tests
make vet           # go vet, gofmt check, staticcheck if installed
make cross         # build, vet, and compile tests for linux, darwin, windows on amd64 and arm64
make ci            # vet, test, cross
make e2e           # end-to-end tests against bin/wisp
make web           # rebuild webui/dist (needs Node and npm)
make help          # all targets
```

See [test/e2e](test/e2e/README.md) for the end-to-end suite,
[test/soak](test/soak/README.md) for the soak test, and [tools/remotetest](tools/remotetest/README.md) for running tests
on other machines. `make vt-update` translates a new engine release and needs Zig ([vt/README.md](vt/README.md)).

## License

wisp is under the MIT license; see [LICENSE](LICENSE). The binary also contains third-party code and fonts under their own
licenses, and the release archives carry all of their notices in `licenses/`:

- The terminal engine in `vt/` is [Ghostty](https://github.com/ghostty-org/ghostty)'s libghostty-vt, translated to Go,
  with parts of the Zig standard library and uucode (all MIT); see [vt/third_party](vt/third_party/README.md).
- The fonts for PNG rendering; see [render/fonts/assets/licenses](render/fonts/assets/licenses).
- The web dashboard bundles xterm.js (MIT) and the IBM Plex Sans and JetBrains Mono web fonts (OFL); see
  [webui/third_party](webui/third_party/README.md).
- Go module dependencies, listed with their licenses in `licenses/go-modules.txt` of each archive.
