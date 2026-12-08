---
name: wisp
description: Drive interactive terminal programs (vim, htop, REPLs, installers, curses or Bubble Tea TUIs) headlessly with the `wisp` CLI. Use when a program needs a real TTY, draws a full-screen UI, or needs keys like arrows, Esc, or Ctrl-C. Not needed for commands that work with plain pipes.
---

# wisp

`wisp` runs programs in emulated terminals owned by a background server
(started automatically). You start a session, type into it, wait for the
screen to change, and read the screen back as text.

## Core loop

```sh
id=$(wisp run vim notes.txt)                  # prints the session id (_s...)
wisp wait $id --match 'notes.txt'             # wait for the UI; never guess with sleep
wisp do $id -k 'ihello world<Esc>' -m 'hello world'   # type, then wait
wisp view $id                                 # the screen as text
wisp do $id -k ':wq<Enter>' -e -w 5s          # type, then wait for the end
wisp remove $id                               # forget the ended session
```

- `wisp run [-n name] [-s WxH] [-C dir] [-E K=V]... [--clean-env] [--detached-idle DUR] [--max-lifetime DUR] <cmd...>`:
  runs in your current directory with your environment (`--clean-env`
  starts empty plus `-E` entries). The terminal is 120x40 unless `-s`
  (or `WISP_SIZE`) says otherwise.
- Every command that takes a session accepts its id, its number (the `#`
  column of `wisp list`), or its name (`wisp run -n web npm start`, then
  `wisp wait web -m Listening`). Names are unique among running
  sessions: `run -n` fails while one runs with the name (`--if-exists
  keep|replace|suffix` changes that). Commands that take several
  sessions (stop, remove, ack, list, wait --any) also take patterns with
  `*` and `?` (quote them).
- Durations always take a unit: `500ms`, `5s`, `2m`, `1h`, `7d` (or
  plain `0`).
- `wisp view <id>`: the visible screen. `-j` prints JSON with the text,
  the 1-based cursor, and the session's status. `-s` adds history;
  `--tail N` keeps the last N lines; `--region R:C:H:W` slices a 1-based
  rectangle; `--max-bytes N` caps the output; `--numbers` prefixes row
  numbers; `--since SEQ|input|start` prints only lines that changed
  after a seq, the latest input, or the start. `--styles` adds `base:
  ...` (the style of most cells) and `ROW:C1-C2 key=value... "text"` per
  run of cells styled otherwise, such as the selected item of a menu.
  `-f vt|html|grid|png` picks other formats.
- `wisp wait <id> [conditions] [-t DUR]`: the first condition (or
  `--and` conjunction) that holds ends the wait (`-m` text on screen,
  `--gone` text left the screen, `--fail` text fails fast with exit 1,
  `-e` ended, `--settled DUR` changed then quiet, `-i DUR` quiet,
  `--changed`, `--hidden-input`, `--hit NAME`, `--prompt`,
  `--command-ended`, `--alt-screen`, `--foreground NAME`). It prints one
  line: `met match#0 _sk3m... seq=N input_seq=N hit_seq=-` (`#0`: the
  first condition given). Exits 3 on timeout (default 30s) with the last
  changed lines on stderr, and 4 when the program ends before a
  condition holds; `-e` is met (exit 0) however the program ended, and
  the line ends with `exit=CODE`. `--view` (or `--view-changed`) also
  prints the screen.
- Type a command and wait for what is new since that input in one call:
  `wisp do $id -s make -k '<Enter>' -m '$ ' -t 10m` ignores the prompt
  `make` was typed on and is met by the next prompt; the echo of the
  typed text is no match unless `--no-echo`. Use `--and` to require
  several conditions at once and `--fail ERROR` to fail as soon as an
  error text appears. `wisp help conditions` has the details.
- After a key or a resize, wait with `--settled DUR`, not `-i`: `wisp do
  $id -k j --settled 200ms` is met once the screen changed after the key
  and then stayed quiet for 200ms, while `-i` can be met before the
  program reacted. `--gone TEXT` waits until text leaves the screen:
  `wisp do $id -k '<Enter>' --gone 'Loading' -w 30s`.
- `--hidden-input` waits for a password prompt (input read without
  echo), and `--secret VAR` types `$VAR` only while one is open, kept out
  of recordings: `wisp do $id -k 'sudo make install<Enter>'
  --hidden-input --secret PW -k '<Enter>' -m '$ ' -t 10m`. A refused
  secret types nothing and exits 5. Not on Windows ConPTY.
- Alerts watch for a dialog: `wisp run -n agent --alert 'approve=Do you
  want to proceed?' -- ./agent` (or `wisp alert add $id NAME=TEXT
  [--icase] [--regex]`) makes a line that comes to show the text a hit.
  `wisp wait $id --hit approve -t 10m` waits for a hit after the latest
  input and prints `hit N approve <line>` after its outcome line. Answer
  with `wisp do $id --reply-to N -k 'y<Enter>' --hit approve -w 10m`: it
  types nothing (exit 5) if anyone typed since hit N. `[alerts]` in the
  config file gives every `run` default alerts.
- `wisp run -m 'Listening on' -t 1m -- npm start` starts and waits in
  one step: it prints the id, then the outcome line; the session keeps
  running if the wait fails. `wisp wait a b -m DONE --any` waits on
  several sessions.
- `wisp stop <session>...` ends running sessions; `wisp remove
  <session>...` forgets ended ones; `wisp respawn <session> [-- cmd...]`
  runs an ended one's program again in the same session; `wisp rename
  <session> <name>` renames; `wisp update <session> [--attention TEXT |
  --no-attention] [--meta K=V]...` changes metadata or the attention
  flag. Sessions outlive your command: always clean up, e.g. `wisp
  remove -f 'job-*'` (or pass `--detached-idle` / `--max-lifetime`).
- `wisp list` shows every session as a table (#, ID, NAME, STATE such as
  running, password?, quiet 3m, bell, done, stopped, failed 2, lost;
  AGE; CMD); `wisp list -j` gives each session's full status. `!` marks
  a session that rang the bell, sent a notification, had an alert hit,
  or ended since it was last seen; `wisp ack <session>` clears it.
  `wisp status <id>` shows one session in detail.
- `wisp events [<session>...] --count 1 -t 10m` blocks until something
  happens to those sessions (started, ended, bell, notification,
  password?, alert hit, command_ended, renamed) and prints a line for
  it, or exits 3 when nothing did; `-j` prints the stream's JSON frames,
  `-i 30s` adds idle/active.
- An ended session keeps its final screen and exit status, so `wisp
  view` works after the program exits. To keep all output of a program,
  record it: `wisp run --record-file out.cast <cmd...>`.
- Exit codes: 0 ok, 1 runtime failure or `--fail` condition hit
  (message on stderr), 2 bad arguments, 3 timeout, 4 the session ended
  first (input to an ended session, a wait it never met), 5 a guard of
  do refused the input. `wisp help <command>` has details.

## Input

- `wisp key <id> <keys...>`: `<Enter>` `<Esc>` `<Tab>` `<BS>` `<Up>`
  `<PgDn>` `<LT>` `<GT>` `<F5>`, modifiers inside brackets: `<C-c>`
  `<M-x>` `<S-Tab>`; one argument may hold several (`':wq<Enter>'`).
  Everything else is typed as text, so `Enter` types five letters. Quote
  keys for the shell. `key` has no options. `wisp type <id> TEXT` types
  text as it is; `wisp paste <id> TEXT` (or `--stdin`) pastes.
- `wisp do <id> STEP...` runs steps in order: `-k KEYS`, `-s TEXT`
  (raw, no newline added), `-p TEXT` or `--stdin` (pasted, bracketed
  when the program asks), `--mouse left,X,Y` (a click at 1-based
  column/row cells, matching `view`; `left:release,X,Y` for one event;
  also `wheel-up`/`wheel-down`), `--focus on|off`, `--sleep DUR`, and
  conditions with `-w DUR` per condition step. Input steps in a row are
  typed as one batch nothing interrupts.
- `--unless-attached` types nothing while someone is attached as writer;
  `--if-input-seq N` (N from an outcome line) types nothing if anyone
  typed since. `wisp resize <id> WxH` resizes and prints the seq of the
  resize; `wisp do <id> --resize 60x24 --settled 200ms -w 2s` resizes and
  waits for the redraw in one step.

## Sharing a session with a person

- When a person may type into the same session (they attached with
  `wisp attach`), mark your input as an assistant's: `export
  WISP_ASSISTANT=1` (or `wisp do --assistant`). It then waits while the
  person is attached as writer or typed in the last 2s, while a
  password prompt or a box is open, and while they paused you; it fails with
  `guard assistant` (exit 5) when the session's policy gives it no time
  to wait (`wisp run --assistant-yield writer|typing|off
  --assistant-quiet DUR --assistant-wait DUR`).
- `wisp pause <session>` (needs operate) hides the session from
  assistants holding watch or suggest tokens until `wisp resume`: their
  requests fail with `paused` and their streams end; afterwards they get
  no records of the commands that ran meanwhile, only their count (`wisp status`: `assistants: 3
  commands unseen`). Do not try to work around a pause; wait for the
  person.
- With a suggest token you cannot type; propose instead: `wisp
  suggestion add <session> 'make test' --note 'why'`. The person sees it
  in their drawn view (F9 accepts, F10 dismisses) or with `wisp
  suggestion list`, and types it with their own rights with `wisp
  suggestion accept <session> [--enter]`; `wisp suggestion dismiss`
  withdraws it. A token added with `wisp token add --assistant` always
  types as an assistant, whatever you set.
- `wisp commands <session>` lists the commands a shell ran. Without
  shell integration (for example inside ssh), wisp guesses them from the
  lines typed at prompt-looking lines; guessed records print `exit=?`
  and carry `"guessed": true` in `-j`.

## Evidence

- `wisp png <id> shot.png` (or `-` for stdout) renders the screen here
  from the cell grid; options include `--cursor`, `--region R:C:H:W`,
  `--scale N`, `--font`, and `--palette`.
- `wisp do <id> -k 'ihello<Esc>:w<Enter>' -m written --record-file
  save.trace` records a whole flow as a trace (`.cast`: asciicast).
- `wisp record start <id> file.cast` starts a recording; `wisp record
  mark <id> LABEL` adds a mark; `wisp record rotate <id>` seals the file
  and continues in a new one; `wisp record status <id>`; `wisp record
  stop <id>` stops it and prints how. `wisp record live <id> out.cast`
  writes the live stream here instead. `wisp play file.cast` plays one.

## Watching live and the server

- The user can watch: `wisp attach <id>` in their terminal shows the
  session live and makes them its writer (`-r` only watches); Ctrl-q,
  then d, detaches. Do not attach from scripts; use `view` and `wait`.
- A session you end with `wisp stop` is not marked for the user; one
  that ends by itself is, until someone looks at it.
- `wisp daemon status` shows the server without starting one; `wisp
  version -j` prints the version and capabilities.
- `wisp --socket PATH <command>` (or `WISP_SOCKET=PATH`) uses a server
  that another program started with `wisp daemon run --socket PATH`; it
  never starts one.
- `wisp --remote NAME <command>` (or `WISP_REMOTE`) uses a server on
  another machine that `wisp remote add NAME URL` stored; that server
  runs `wisp daemon run --listen ADDR`. `wisp web` opens the web
  dashboard in the user's browser, logged in.
- `wisp daemon stop` stops every running session and the server. It
  acts on all sessions, not only yours: clean up your own with `stop`
  and `remove`.

## Pitfalls

- Wait for a program that is still starting before typing into it:
  `wisp wait <id> -m PROMPT`, or start it with `wisp run -m PROMPT`; a
  guessed `--sleep` is too short on a slow machine.
- `wait -m` matches logical lines (wrapped rows joined) on the screen,
  plus lines that scrolled away while it waited; it cannot find text
  that scrolled away before.
- A program that stopped reading input makes `key`/`do` fail after 5 s;
  check the screen. Only one batch types into a session at a time.
