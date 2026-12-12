# wisp command-line reference

The `wisp` command runs programs in emulated terminals and drives them from scripts, from coding assistants, or by hand.
It is a thin wrapper over wisp's library packages: the command tree lives in package `cli`, and `cmd/wisp` connects it to
a real server. Everything the command does, a host program can also do through the Go packages or the wire API
([api.md](api.md)).

Most commands talk to the server that owns the sessions, the realm's manager. A command that needs the server and finds
none running starts one: it launches a detached copy of the same `wisp` binary as the manager and waits until it answers.
The manager keeps running after the command exits. Only the default local server is ever started this way. A command
given `--socket`, `WISP_SOCKET`, `--remote`, or `WISP_REMOTE` only connects and fails when nothing answers, and a few
commands never start a server at all (`daemon status`, `daemon stop`, `sessions upgrade`, and shell completion).

To get help:

- `wisp help` or `wisp --help` lists the commands in task order. `wisp help COMMAND` or `wisp COMMAND --help` shows one
  command with its flags and examples.
- `wisp help conditions` explains the conditions that `wait`, `run`, `do`, and `record start` wait for.
- `wisp help env` lists environment variables, and `wisp help config` shows every config file setting.
- `wisp help agent` prints a guide for coding assistants that drive wisp, ready to save as a skill file. Its source is
  [cli/agent.md](../cli/agent.md).

A bare `wisp` in a terminal opens the launcher, a full-screen list of sessions to attach to. In a script or a pipe a bare
`wisp` is a usage error. In the launcher, `n` starts a shell and attaches to it, and `s` does the same for an id or group
of the start file. When an attached program ends, the launcher shows its list again, with the session marked as ended and
its last screen in the preview; an attach outside the launcher ends with the program's exit code instead. The preview,
and the viewer that Enter opens, show a session that is taller than the space they have from its last rows that hold
text or the cursor, where a prompt or a program's input usually is.

Press `a` to attach. As in `wisp attach`, a single full-size session uses the normal screen, so shortcuts such as
Shift+PageUp and Shift+PageDown work in terminals that bind them to scrollback. Detaching returns to the launcher.
The session's output remains in your terminal history after you quit. Set `[attach] alt_screen = true` to keep it out.

## Contents

- [Basics](#basics): the server, global flags, session references, durations
- [Shared flag sets](#shared-flag-sets): conditions, screen output, attach
- [Sessions](#sessions): `run`, `start`, `list`, `status`, `stop`, `remove`, `respawn`, `rename`, `update`, `ack`,
  `lease`, `events`, `pause`, `resume`
- [Input](#input): `do`, `key`, `type`, `paste`, `resize`, `suggestion`
- [Output](#output): `view`, `png`, `wait`, `attach`, `sweep`, `commands`
- [Groups, recordings, and the server](#groups-recordings-and-the-server): `alert`, `record`, `play`, `group`, `script`,
  `daemon`, `sessions`, `token`, `web`, `remote`
- [Other](#other): `config`, `completion`, `version`, `help`, hidden commands
- [Exit codes](#exit-codes), [Environment variables](#environment-variables), [Config file](#config-file),
  [Files and directories](#files-and-directories)

## Basics

### Which server a command talks to

Each user has one default local server per machine. Its socket is `$XDG_RUNTIME_DIR/wisp/manager.sock` (or
`$TMPDIR/wisp-UID/manager.sock`, usually under `/tmp`, when `XDG_RUNTIME_DIR` is unset); on Windows it is a named pipe
derived from `%LOCALAPPDATA%\wisp`. A command picks its server in this order:

1. `--remote NAME|URL`: a server on another machine, reached over HTTPS. The flag wins over `--socket` and `WISP_SOCKET`.
   A bare name is looked up in the remotes list (see [`remote`](#remote)); a value with `://` is a URL. Nothing is
   started.
2. `--socket PATH`, else `WISP_SOCKET`: the server listening on that socket (or named pipe). Nothing is started.
3. `WISP_REMOTE`, only when no socket is set: a remote server, as with `--remote`.
4. Otherwise the default local server, started on first use as described above.

A server that a command starts reads `persist` from the `[daemon]` section of the config file: with `persist = true` it
keeps ended sessions across restarts. A server that already runs keeps its own setting.

### Global flags

Global flags go before or after the command name: `wisp --socket /tmp/s list` and `wisp list --socket /tmp/s` are the
same. A command's own flag of the same name wins after it: `daemon run --socket PATH` is where that server listens, and
`events --verbose` prints more events.

| Flag | Type and default | Meaning |
|---|---|---|
| `--socket PATH` | string | Talk to the server listening on PATH and never start one (`WISP_SOCKET`). |
| `--remote NAME` | string | Talk to the remote server NAME or URL (`WISP_REMOTE`). |
| `--allow-lower-server` | switch | On Windows, let an elevated wisp use a server that is not elevated (`[client] allow_lower_server`). |
| `--config PATH` | string | Read the config file at PATH (`WISP_CONFIG`). An empty PATH reads no file. |
| `-v`, `--verbose` | count | Log more diagnostics to stderr; `-vv` logs debug messages. |
| `-V`, `--version` | switch | Print the version, as `wisp version` does. |
| `-h`, `--help` | switch | Show help. Every command has it. |

### Session references

Wherever a command takes `<session>`, you can give the session's id (`_s` and 16 characters), its number (`3`), its
name (`build`), or `GROUP/MEMBER` for a group member. A name refers to the running session with that name, else the most
recently ended one. Names are unique: a session that takes a name, by `run`, `start`, or `rename`, takes it from an
ended session that had it, which keeps its number. The full rules are in [api.md section 1.3](api.md#13-names-and-references).

Commands that take several sessions (`<session>...`) also take patterns, in which `*` matches any run of characters and
`?` matches one character. Quote them for the shell. `'*'` matches every session, named or not; other patterns match
names only. A command that takes one session also accepts a pattern, as long as it matches exactly one session.

A name is 1 to 64 letters, digits, `.`, `_`, and `-`, starts with a letter or digit, and is not all digits.

### Durations, sizes, and byte counts

- A `DUR` is a number with a unit (`ms`, `s`, `m`, `h`, `d`), several of them in a row, or `0`: `500ms`, `5s`, `2m`,
  `1h`, `7d`, `1m30s`.
- A size is `WxH` in cells, such as `120x40`.
- A byte count is a number of bytes, optionally with `K`, `M`, or `G`, such as `8M`.

## Shared flag sets

Several commands share the same groups of flags. They are listed once here, and the command sections refer to them.

### Condition flags

`wait`, `run`, `do`, and `record start` wait for conditions. Several conditions are alternatives: the first that holds
wins. `--and` joins the conditions before and after it into one that needs both (up to 8). The server checks the
conditions after every change of the screen. `wisp help conditions` explains each one in more depth.

| Flag | Type and default | Meaning |
|---|---|---|
| `-m`, `--match TEXT` | string | TEXT appears on a line of the screen, or on a line that scrolled into the history while waiting. Wrapped rows are joined, and spaces the program wrote at the end of a screen line count, so `-m '$ '` meets a bare prompt. At most 4 KiB, no line breaks. |
| `--gone TEXT` | string | TEXT, on the screen when the wait started or later, is gone from it. |
| `--fail TEXT` | string | End at once with outcome `failed` (exit 1) when TEXT appears. Not with `--and`, and not in `record start`. |
| `--and` | switch | Join the conditions before and after into one that needs both. |
| `-e`, `--ended` | switch | The program has ended, however it ended. |
| `--settled DUR` | duration | The screen changed after the start, then its text stayed the same for DUR. Use it, not `-i`, after a key or a resize. |
| `-i`, `--idle DUR` | duration | The screen's text has not changed for DUR. |
| `--changed` | switch | The text of some line changed after the start. |
| `--hidden-input` | switch | The program reads input without echo, as a password prompt does (not on Windows ConPTY). |
| `--hit NAME` | string | The alert NAME hit after the latest input; `'*'` means any alert. See [`alert`](#alert). |
| `--prompt` | switch | The shell shows its primary prompt (needs OSC 133 shell integration). |
| `--command-ended` | switch | A shell command ended (OSC 133). With `-j` the result carries the command's record. |
| `--alt-screen` | switch | The terminal shows its alternate screen. |
| `--no-alt-screen` | switch | The terminal shows its normal screen. |
| `--foreground NAME` | string | The terminal's foreground program is NAME. |
| `--icase` | switch | `--match`, `--gone`, and `--fail` ignore case. |
| `--regex` | switch | `--match`, `--gone`, and `--fail` take an RE2 regular expression, matched per line; `^` and `$` are the line's ends. |
| `--after-hit N` | uint | With `--hit`: hits numbered above N count, instead of those after the latest input. |
| `-t`, `--timeout DUR` | duration, default `30s` | Give up after DUR. The server allows at most 10m. Not in `record start`. |

`wait` also has `--after-input` and `--since SEQ`, and `do` has `--no-echo` and `-w`; see those commands.

### Screen output flags

`wait`, `run` (with conditions), and `do` print an outcome line for each wait. These flags add the screen to it.

| Flag | Type and default | Meaning |
|---|---|---|
| `--view` | switch | Print the screen after the outcome line. |
| `--stats` | switch | Add what the program did while waiting to the outcome line. |
| `--view-changed` | switch | Print only the lines that changed since the start. |
| `--tail N` | int | Only the last N lines. |
| `--region R:C:ROWS:COLS` | string | Only the 1-based rectangle ROW:COL:ROWS:COLS. |
| `--max-bytes N` | int | Cut the text to at most N bytes. |
| `--numbers` | switch | Put each line's row number before it: 1 for the top visible row, 0 and below for history. |
| `--styles` | switch | After the text, list the runs of cells styled differently from most cells. |

### Attach flags

`attach`, `run -a`, and `respawn -a` connect your terminal to a session. These flags control that connection. The
detach key is Ctrl-Q (`^Q`) unless `--key`, `WISP_KEY`, or `key` in the `[attach]` section of the config file says
otherwise.

| Flag | Type and default | Meaning |
|---|---|---|
| `--read-only` | switch | Only watch: keys other than the detach key are ignored. `attach` also takes `-r`. |
| `--preview` | switch | Watch without counting as a viewer, so idle limits still apply. |
| `--take` | switch | Take the writer role from the current writer. `attach` calls it `-f`, `--force`. |
| `--key KEY` | string, default `^Q` | The detach key: `^X`, `<C-x>`, `Ctrl-X`, or one character. `attach` also takes `-k`. |
| `--label NAME` | string, default the terminal's name | What this writer calls itself. |
| `--no-resize` | switch | Never resize the session to this terminal. |
| `--no-detach` | switch | The detach key goes to the program while this attach writes. |
| `--history N` | int, default 10000 | First write the last N rows of history. |
| `--filter-queries` | switch | Remove terminal queries from the output. |
| `--on-slow MODE` | string, default `resync` | When this terminal reads too slowly: `resync` (skip to a fresh picture), `end` (end the attach), or `retain` (the server keeps what is unread up to its live retention, then skips to a fresh picture). |
| `--quiet` | switch | Print no detach message. `attach` also takes `-q`. |
| `--raw` | switch | Pass the program's output through instead of drawing it (`[attach] raw`). |
| `--drawn` | switch | Draw the session even when the config file sets `raw = true`. |
| `--menu MODE` | string, default `session` | Drawn view: `off` makes the detach key detach at once instead of opening the menu; `session` or `full` (which adds `L` for the launcher) pick the menu. |
| `--bar MODE` | string, default `auto` | Drawn view: the status bar, `auto` (shown while it has something to say), `always`, or `off`. |
| `--stop` | switch | Drawn view: stop the session when this view ends before the session does. |
| `--script FILE` | repeatable | Drawn view: run the Lua extension FILE (`FILE,MODULE.lua,...` for an extension with modules; see [extensions.md](extensions.md)). |

How to detach: in the drawn view (the default), the detach key opens a menu, and `d` detaches (`?` lists the other
menu keys). Pressing the detach key again in the menu sends it to the program, unless `--double-tap` says otherwise.
With `--raw` or `--menu off`, the detach key detaches at once.

The menu is a card above the bar that lists its keys in columns (Session, Boxes, Group or Sessions, View); each key acts
at once. Space, or any character that is not a menu key, starts a search: typing filters the menu's actions, actions
that extensions offer (`wisp.action(id, fn, {palette = "Label"})`), the group's members, and the other sessions. Up and
Down choose, Enter runs the choice or switches to the session, Backspace on an empty query goes back to the card, and
Esc closes. A window too small for the card shows the menu as one row at the bottom instead.

`/` in the menu opens copy mode: the session's history and screen as they were at that moment, in place of the live
picture, with a prompt on the last row. Typing searches (case does not matter) and highlights every match; Enter keeps
the query, `n` steps to the older match and `N` to the newer one, and `y` copies the current match's line, or the rows
shown, to your clipboard (OSC 52; not when `--pass` withholds the clipboard). The wheel, the arrows, PgUp and PgDn,
and `g`/`G` scroll. Keys never reach the program while copy mode is on, and the program keeps running; Esc goes back
to the live picture. Copy mode reads at most 4 MiB of history and marks at most 10000 matches.

`Tab` in the menu opens the overview: every session you may see (in a group's view, its members) as tiles with the
session's number, name, state, a production badge, and a few rows of its screen (the last rows, or the middle of a
full-screen program's screen). A session reading a password shows "input masked" instead of its screen. Tiles are
snapshots read again only when the session changed, at most four times a second (once a second over a slow link).
Arrows or `h j k l` move, Enter or a click switches to the chosen session in place, and Esc goes back. The chosen
tile's frame then grows to the whole window, unless `[attach] motion` is `off`.

In a group's view, `|` puts the running members side by side, `-` stacks them, `t` shows them as tiles, and `z` shows
the member with the keyboard alone again (the palette offers the same as "Layout: ..."). Each member then has a frame,
drawn in the accent while it has the keyboard, and a click on another member gives it the keyboard. A layout change
resizes each session once, to the inside of its frame. `g` shows or hides a side rail at the left that lists the
members with their state, 18 columns wide, or 3 columns of icons in a window narrower than 100 columns; a click on a
member there gives it the keyboard. A group that declares an extension named `layout` or `rail` replaces the built-in
one.

The drawn view's bar names the session the keys go to, with its environment and host from the session's `env` and
`host` meta keys (`wisp run --meta env=prod --meta host=db1 ...`); a production session (see `[attach] prod_env`) gets
a colored edge and badge. The bar also says when the view is read-only, when any recording runs, when the program reads
hidden input ("input masked"), when another client types, and which other sessions need you, such as "#7 approve?" (an
assistant's suggestion waits) or "#12 cmd ✗ 1" (the shell's last command failed). In the menu, `!` switches to the most
urgent of them and `l` lists every session by urgency; both switch in place. When another session comes to need you, a
toast at the top right names it for a few seconds. In a group's view the bar shows the members as tabs, the one in
front underlined. `C` lists the commands that ran in the
session, with their exit codes and who typed them, and attaching says what others ran since the session was last seen.

## Sessions

### run

```
wisp run [options] [--] <cmd...>
```

Starts `<cmd...>` in a new emulated terminal and prints the new session's id. The program runs in your current directory
with your environment, minus the variables that describe your own terminal (`TERM_PROGRAM`, `TMUX`, `STY`, and others)
and minus wisp's own client settings (`WISP_SOCKET`, `WISP_CONFIG`, `WISP_TOKEN`, `WISP_TOKENS`, `WISP_SESSION`).
`TERM` is wisp's, and `WISP_SESSION` is set to the new session's id. The session keeps running after `run` exits.

Options stop at the first argument that is not a flag, so `wisp run vim -n` passes `-n` to vim. Use `--` when the
command itself starts with a dash.

With conditions, `run` prints the id and then waits as `wait` does, counting from the program's first byte, and exits
as `wait` does. When the wait fails, the session keeps running. Conditions cannot be combined with `-a` or `--lease`.

While a running session has the name, `run -n NAME` fails unless `--if-exists` says otherwise. Names stay unique: an
ended session that has the name gives it up to the new session and stays unnamed, with its number, final screen, and
history (the launcher lists it by number). `--lock` locks the
session with a new token of role `own`, which `run` prints once on stderr; your later commands find it in your token
store, and other processes need it in `WISP_TOKEN`. Alerts watch the session from its first byte: those from `--alert`,
plus the `[alerts]` of the config file unless `--no-default-alerts`.

`--over SESSION` starts the session as a box, drawn over SESSION in a drawn attach. `run` then waits until the box's
program ends, removes the box, and prints one line: `ended <id> exit=N held=yes|no shown=yes|no`,
`stopped <id> reason=unseen|under|stopped ...`, or `lost <id>`. With `-t`, the box is stopped when nobody typed into
it within DUR (with `--grab never`, when no view showed it). The exit code is the program's own when it ended by itself
in a box someone typed into, 3 for `reason=unseen`, and 4 otherwise. Without a size setting a box is 64x12.

Session flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `-n`, `--name NAME` | string | Name the session. |
| `-s`, `--size WxH` | string, default `120x40` | Terminal size (`WISP_SIZE`, `[run] size`). With `-a` and no size, the session takes your terminal's size. |
| `-C`, `--cwd DIR` | string, default the current directory | Working directory. |
| `-E`, `--env K=V` | repeatable | Set an environment variable; `K=` sets it empty. |
| `--clean-env` | switch | Start with an empty environment plus the `-E` entries. |
| `--scrollback BYTES` | string, default the server's | History memory in bytes, or with `K`, `M`, or `G` (`WISP_SCROLLBACK`, `[run] scrollback`). |
| `--detached-idle DUR` | duration, default no limit | Stop after DUR without a viewer or writer attached (`[run] detached_idle`). |
| `--max-lifetime DUR` | duration, default no limit | Stop DUR after the program started (`[run] max_lifetime`). |
| `--if-exists MODE` | string, default `fail` | When a running session has the name: `fail`, `keep`, `replace`, or `suffix`. |
| `--group G` | string | Make the session a member of group G, named `G/MEMBER`. Not with `--name`. |
| `--member M` | string, default the program's name | With `--group`: the member's name. Without it, `--if-exists` defaults to `suffix`. |
| `--meta K=V` | repeatable | Caller metadata. |
| `--lease` | switch | Print the id and keep the session alive only while this command runs (see [`lease`](#lease)). |
| `--clipboard` | switch | Let the program's clipboard writes (OSC 52) reach attached terminals. |
| `--self-meta KEYS` | comma list | Let the program set these meta keys of its own session. |
| `--assistant-yield MODE` | string, default `writer` | Assistant input waits for people: `writer`, `typing`, or `off`. |
| `--assistant-quiet DUR` | duration, default `2s` | Assistant input waits DUR after a person typed. |
| `--assistant-wait DUR` | duration, default 0 | Assistant input waits at most DUR for people, then fails. |
| `--lock` | switch | Lock the session with a new `own` token, printed once (with `-j`, also as `token` in the JSON). Not with `--lease` or `--group`. Needs the server's `locks` feature. |
| `--alert NAME=TEXT` | repeatable | Watch for TEXT under NAME. |
| `--no-default-alerts` | switch | Leave out the config file's alerts. |

Recording flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `-r`, `--record` | switch | Record from the first byte into the server's recording directory. |
| `--record-file FILE` | string | Record from the first byte into FILE (`.cast` or `.trace`). Not with `-r`. |
| `--record-format FMT` | string, default `cast` | With `-r` or `--record-file`: `cast` or `trace`. |
| `--record-input` | switch | With `-r` or `--record-file`: record input in a cast too. All input is recorded as typed, also in full-screen programs; lines that look like secrets are marked (see [record](#record)). |
| `--record-max DUR` | duration | With `-r` or `--record-file`: stop recording after DUR. |
| `--record-secrets MODE` | string, default `mark` | With `-r` or `--record-file`: what happens to suspected secrets: `mark`, `seal`, or `drop`. |
| `--record-seal-key KEY` | string | With `-r` or `--record-file`: seal suspected secrets to this public key, or to the key in this file. |
| `--passwords` | switch | With `-r` or `--record-file`: record every line as typed, without secret marks. |

Box flags (`--over`; not with `-a`, conditions, `--if-exists`, `--group`, or `--lease`):

| Flag | Type and default | Meaning |
|---|---|---|
| `--over SESSION` | string | Start the session as a box drawn over SESSION, and wait until it ends. |
| `--title TEXT` | string | The text on the box's border. |
| `--backdrop MODE` | string | How SESSION shows while the box has the keys: `frozen` or `live`. |
| `--grab MODE` | string, default `pause` | When the box takes the keys: `pause`, `now`, or `never`. |

Attach and output flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `-a`, `--attach` | switch | Attach this terminal to the session instead of printing its id. Needs a terminal. |
| attach flags | | `--read-only`, `--preview`, `--take`, `--key`, `--label`, `--no-resize`, `--no-detach`, `--history`, `--filter-queries`, `--on-slow`, `--quiet`, `--raw`, `--drawn`, `--menu`, `--bar`, `--stop`, `--script`; see [Attach flags](#attach-flags). The other drawn-view settings come from the config file. |
| condition flags | | See [Condition flags](#condition-flags). |
| output flags | | See [Screen output flags](#screen-output-flags). |
| `-j`, `--json` | switch | Print the session as JSON, with the wait's result under `"wait"`. |

Examples:

```sh
wisp run vim
wisp run -m 'Listening on' -t 1m -- npm start
wisp run -n build --if-exists replace -s 120x40 -- make -j8
wisp run -n agent --alert 'approve=Do you want to proceed?' -- ./agent
```

### start

```
wisp start [<id>...] | GROUP[/MEMBER] | --check [<id>] | --record ID [-- CMD...]
```

Opens a session from the start file and brings it to a known state: it runs the steps of the start block for `<id>` in
a new session named `<id>`, each typing something and waiting for the text that should follow, and then attaches your
terminal in a drawn view. Steps can log in through jump hosts, start a dev server, or answer an installer. A failing step
stops the run, and `start` reports which step failed, where it is in the file, and what the session showed. Without an
id, `start` lists the ids and groups in the file.

Several ids start one after another without attaching. Each reports when it is ready, and `start` prints the sessions'
ids and exits with the code of the first that failed. A session that already runs is kept, and its steps do not run
again. `start GROUP` declares the group, starts its members through their blocks as `GROUP/MEMBER`, and attaches to the
group.

The start file is `$XDG_CONFIG_HOME/wisp/start` (by default `~/.config/wisp/start`); `WISP_START` names another file,
and an empty `WISP_START` reads none. `start` refuses the file when another user owns it or group or others may write
it, since its steps type into your sessions. `wisp start --help` describes the file format. `--record ID` starts a command (default `$SHELL`) attached, records what you type while you log in by hand,
and after you detach offers to append the block it made to the file.

| Flag | Type and default | Meaning |
|---|---|---|
| `-d`, `--detached` | switch | Do not attach; print the session's id. |
| `--new` | switch | Start another session even if one has the name, named `ID-2`. |
| `-A`, `--atomic` | switch | When a start fails, stop every session this run opened and start no more. |
| `--check` | switch | Read the file and report every problem; with an id, print its steps. |
| `--if-exists MODE` | string, default `keep` | For a group: `keep` or `replace`. |
| `-j`, `--json` | switch | Print structured JSON output (without attaching). |
| `--record` | switch | Start ID (COMMAND after `--`, default `$SHELL`) attached, and write its block from what you do. |

Exit codes: 0 done; 1 a failure text stopped the run, or the program ended with another status; 2 bad arguments or a
broken file; 3 a check timed out; 4 the session ended; 5 nothing was typed because a guard refused the input. Once
attached, `start` exits as `attach` does.

### list

```
wisp list [<session>...]
```

Alias: `ls`. Prints one table of sessions, the same in a terminal and in a pipe, with the columns `!`, `#`, `ID`,
`NAME`, `STATE`, `AGE`, and `CMD`. `!` marks a session that needs you: since it was last seen it rang the bell, sent a
notification, had an alert hit, was flagged, or ended by itself. `ack` clears the mark. With sessions given, only those
are listed.

| Flag | Type and default | Meaning |
|---|---|---|
| `--group NAME` | string | Only the sessions of group NAME. |
| `--state STATE` | string | Only sessions in state `pending`, `running`, `ended`, or `lost`. |
| `--meta K=V` | repeatable | Only sessions whose metadata has K=V. |
| `-j`, `--json` | switch | Print `{"sessions": [...]}` with each session's full status. |

### status

```
wisp status <session>
```

Prints what the server knows about one session: its program, terminal, activity, attention, and clients.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the full session object as JSON. |

### stop

```
wisp stop <session>...
```

Ends the programs of the sessions the way closing a terminal would: it hangs up the terminal (SIGHUP, then SIGTERM) and kills what is left after the grace period. On Windows, which has no
such signals, it ends the program's job at once and ignores the grace period. The sessions stay listed with their final
screens until `remove`. All the picked sessions stop at the same time. A pattern must match at least one running
session, and when one session cannot be stopped, the others still are and the exit code is 1.

| Flag | Type and default | Meaning |
|---|---|---|
| `--grace DUR` | duration, default `2s` | Time between the hang-up and the kill; ignored on Windows. |
| `--kill` | switch | Kill the programs at once. |
| `-j`, `--json` | switch | Print `{"results": [...]}`: per session the reference, id, ok, and on failure code and error. |

### remove

```
wisp remove <session>...
```

Alias: `rm`. Forgets ended sessions and everything kept about them: the screen, the exit status, and a recording kept in
the server's directory (never one written to a file you named). Only ended sessions can be removed unless `-f` stops
them first. A pattern skips running sessions unless `-f` is given.

| Flag | Type and default | Meaning |
|---|---|---|
| `-f`, `--force` | switch | Stop running sessions first, and do not fail when a session matches nothing. |
| `-j`, `--json` | switch | Print `{"results": [...]}`, as `stop -j` does. |

### respawn

```
wisp respawn <session> [options] [-- <cmd...>]
```

Alias: `restart`. Starts the program of an ended session again in the same session, so the id, number, name, alerts,
and screen stay. A command after `--` replaces what runs. By default the previous environment and directory stay.

| Flag | Type and default | Meaning |
|---|---|---|
| `-E`, `--env K=V` | repeatable | Set an environment variable for the new program. |
| `--clean-env` | switch | Start from an empty environment plus `-E`, instead of this command's. |
| `-C`, `--cwd DIR` | string | Working directory for the new program. |
| `--meta K=V` | repeatable | Set metadata; an empty V deletes K. |
| `-f`, `--force` | switch | Stop the session first if it still runs. |
| `-a`, `--attach` | switch | Attach this terminal to the session afterwards. |
| attach flags | | As for `run -a`; see [Attach flags](#attach-flags). |
| `-j`, `--json` | switch | Print the session as JSON. |

### rename

```
wisp rename <session> <name>
```

Gives a session another name, following the rules of `run --name`. An empty name (`''`) takes the name away. Group
members keep their `GROUP/MEMBER` name.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the session as JSON. |

### update

```
wisp update <session> [--attention TEXT | --no-attention] [--meta K=V]... [--name NAME]
```

Alias: `patch`. Changes a session's metadata, attention flag, or name in one request. The attention flag marks the
session for people, and `list` shows it with `!`.

| Flag | Type and default | Meaning |
|---|---|---|
| `--attention TEXT` | string | Set the attention flag's text. |
| `--no-attention` | switch | Clear the attention flag. |
| `--meta K=V` | repeatable | Set metadata key K to V; an empty V deletes K. |
| `--name NAME` | string | Rename the session; `''` removes the name. |
| `-j`, `--json` | switch | Print the session as JSON. |

### ack

```
wisp ack <session>...
```

Marks what each session shows now as seen (its bells, notifications, alert hits, and its end), so `list` no longer marks
it with `!`. Anything that happens later marks it again.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print `{"results": [...]}`, as `stop -j` does. |

### lease

```
wisp lease <session>
```

Prints the session's id and waits. When this command ends for any reason, the server stops the session; when the
session ends first, `lease` exits 0. `run --lease` starts a session and holds its lease the same way.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the session as JSON. |

### events

```
wisp events [<session>...]
```

Prints a line for each thing that happens to the sessions, as it happens: the time, the session, and the event. Events
include starts and ends, removals and renames, bells, notifications, password prompts, alert hits, writers attaching
and detaching, and shell commands ending. Without sessions every session counts, including those started later.

`events` runs until it is interrupted (exit 128 plus the signal), until `--count` events came (exit 0), until `-t`
passes (exit 0, or 3 with `--count`), or until the server shuts down (exit 0, or 4 with `--count`).

| Flag | Type and default | Meaning |
|---|---|---|
| `--group NAME` | string | Only the sessions of group NAME. |
| `--meta K=V` | repeatable | Only sessions whose metadata has K=V. |
| `-i`, `--idle DUR` | duration | Also print `idle` when a session's text has not changed for DUR, and `active` after. |
| `--count N` | int | Exit after N events. |
| `-t`, `--timeout DUR` | duration | Exit after DUR. |
| `--verbose` | switch | Also print changes of the title, directory, foreground program, size, and viewers. |
| `-j`, `--json` | switch | Print the stream's frames as JSON lines. |

### pause

```
wisp pause <session>
```

Pauses the session's assistants until `resume`. Tokens that may watch or suggest but not type see nothing of the session
(every request fails with `paused`, and their streams end), and input marked as an assistant's waits. Afterwards,
assistants get only the count of the commands that ran meanwhile, not their records. Pausing and resuming need the
`operate` role, so an assistant cannot resume itself.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the session as JSON. |

### resume

```
wisp resume <session>
```

Lets the session's assistants see it again after `pause`.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the session as JSON. |

## Input

### do

```
wisp do <session> STEP... [options]
```

Alias: `input`. Runs its steps in order: typing, clicking, resizing, and waiting. Input steps that follow each other are
typed as one batch, so no other input lands between them. A condition step waits; right after input it waits only for
what is new since that input, so the echo of the typed command does not count as a match. Several condition steps in a
row are alternatives of one step.

Each condition step prints the line `wait` prints. A step that fails ends `do` with that line, or with one naming the
guard or error, followed by `step=K done=N`. `--use NAME [ARG...]` runs the steps of the start file's block NAME
instead (see [`start`](#start)); there `-t` is how long a check waits unless the block says (default 10s), and on success
nothing is printed.

`--assistant`, or `WISP_ASSISTANT=1`, marks the input as an assistant's. It then waits while people use the session, as
the session's assistant policy says (`run --assistant-yield`), and fails with guard `assistant` after that.

Step flags (order matters):

| Flag | Type and default | Meaning |
|---|---|---|
| `-k`, `--keys KEYS` | string | Type keys in vim notation, as [`key`](#key) takes them; several in one string: `-k ':wq<Enter>'`. |
| `-s`, `--text TEXT` | string | Type text as it is, without adding a line break. |
| `-p`, `--paste TEXT` | string | Paste text as a terminal pastes it. |
| `--stdin` | switch | Paste standard input. |
| `--secret VAR` | string | Type the value of the environment variable VAR as a secret, kept out of recordings. It is typed only while the program reads hidden input, unless `--any-input`. |
| `--sleep DUR` | duration | Wait. Short sleeps stay inside the batch; longer ones run between batches. |
| `--mouse SPEC` | string | A mouse event `BUTTON[:ACTION[:MODS]],X,Y`. Buttons: `left`, `right`, `middle`, `wheel-up`, `wheel-down`, `wheel-left`, `wheel-right`, `none`, `8`, `9`. Actions: `press`, `release`, `motion` (none means a click). Modifiers: `c`, `a`, `s`, `d`. X and Y are 1-based cells. |
| `--focus on\|off` | string | A focus event, sent only if the program asks for them. |
| `--resize WxH` | string | Resize as [`resize`](#resize) does; conditions right after it count from its reflow. |
| condition flags | | Condition steps; see [Condition flags](#condition-flags). In `do`, `--icase` and `--regex` apply to the step they appear in. |
| `--no-echo` | switch | Let the echo of the typed text meet `--match` in this step. |
| `-w`, `--within DUR` | duration | This condition step's deadline. |
| `-t`, `--timeout DUR` | duration, default `30s` | The deadline of a condition step without `-w`. |

Guard and other flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `--use NAME` | string | Run the steps of the start file's block NAME; the words after it are its arguments. |
| `--if-input-seq N` | uint | Type nothing unless the latest input is still the one with `input_seq` N. |
| `--reply-to N` | uint | Type nothing unless alert hit N is not answered yet. |
| `--unless-attached` | switch | Type and resize nothing while a writer is attached. |
| `--assistant` | switch | Mark the input as an assistant's, which waits for people (`WISP_ASSISTANT`). |
| `--at-prompt SEQ` | uint | Type nothing unless the shell waits at the prompt with `prompt_seq` SEQ. |
| `--any-input` | switch | Let `--secret` type without hidden input. |
| `--record-file FILE` | string | Record the whole run to FILE (`.cast` or `.trace`) with its input. |
| `--passwords` | switch | With `--record-file`: record every line as typed, without secret marks. |
| output flags | | See [Screen output flags](#screen-output-flags). |
| `-j`, `--json` | switch | Print each condition step's result as a JSON line. |

Exit codes: 0 every condition step was met; 1 error; 2 bad arguments; 3 a condition step timed out; 4 the session ended
or was removed first; 5 a guard refused the input.

```sh
wisp do 2 -s make -k '<Enter>' -m 'Build finished' -t 10m
wisp do 2 -k j --settled 200ms
wisp do 2 -k 'sudo true<Enter>' --hidden-input --secret PW -k '<Enter>'
wisp do 2 --mouse left,10,3 -m Saved -w 2s
```

### key

```
wisp key <session> <keys...>
```

Alias: `keys`. Types keys in vim notation as one input. Inside an argument, `<...>` names a key: `<Enter>`, `<Esc>`,
`<Tab>`, `<Space>`, `<BS>`, `<Del>`, `<Home>`, `<End>`, `<Ins>`, `<Up>`, `<Down>`, `<Left>`, `<Right>`, `<PgUp>`,
`<PgDn>`, `<F1>` to `<F25>`, `<LT>` and `<GT>` for `<` and `>`, or a character with modifiers: `C` ctrl, `M` or `A`
alt, `S` shift, `D` super, as in `<C-c>`, `<S-Tab>`, `<M-x>`. A bracketed name that is not a key fails, so a typo is
never typed as text. Everything else is typed as text. Keys are encoded for the program's current terminal modes, so
`<Up>` sends what the running program expects.

`key` takes no options: an argument that starts with a dash is typed. Only `--` right before or after the session is
skipped. `WISP_ASSISTANT=1` marks the input as an assistant's.

### type

```
wisp type <session> <text...>
```

Types the text exactly, without key notation and without a line break at the end. Several arguments are joined with
spaces. Use `key` for keys and `paste` for text a terminal pastes. `WISP_ASSISTANT=1` marks the input as an assistant's.
`type` has no flags of its own beyond `-h`.

### paste

```
wisp paste <session> [text] [--stdin]
```

Pastes the text as one message: line endings become CR, and the text is wrapped in bracketed-paste marks when the
program asked for them (mode 2004). Give either the text or `--stdin`. `WISP_ASSISTANT=1` marks the input as an
assistant's.

| Flag | Type and default | Meaning |
|---|---|---|
| `--stdin` | switch | Paste standard input, at most 768 KiB. |

### resize

```
wisp resize <session> WxH
```

Resizes the terminal; the program gets SIGWINCH and the screen reflows. It prints the seq of the resize, or `-` when the
size stays the same. To see the program's redraw, wait for a settled screen after that seq:
`wisp wait 2 --since "$seq" --settled 200ms -t 2s`.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the result as JSON. |

### suggestion

Aliases: `suggestions`, `suggest`. An assistant that may watch a session but not type into it (a `suggest` token)
proposes input with `suggestion add`. A person sees open proposals with `suggestion list`, in `status`, and in drawn
views, and types one with their own rights with `suggestion accept`. A session has at most one open proposal; a new one
replaces it. The session keeps the proposal, so it survives a restart of the server.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `suggestion add` | `wisp suggestion add <session> TEXT` | Proposes input for a session. | `--note TEXT` explains the proposal; `--by NAME` is the name the person sees (default `assistant`). |
| `suggestion list` | `wisp suggestion list [<session>...]` | Lists open proposals, of every session by default. Alias `ls`. | `-j`, `--json` |
| `suggestion accept` | `wisp suggestion accept <session>` | Pastes the open proposal at the cursor as your own input, prints it, and withdraws it. Needs the `operate` role. | `--enter` presses Enter after it. |
| `suggestion dismiss` | `wisp suggestion dismiss <session>` | Withdraws the session's open proposal. | none |

## Output

### view

```
wisp view <session> | --group NAME [--size WxH]
```

Alias: `screen`. Prints the visible screen of the session as text, including an ended session's final screen. With
`--group NAME` it shows a whole group as a drawn attach shows it, with its extensions run once.

| Flag | Type and default | Meaning |
|---|---|---|
| `-f`, `--format FMT` | string, default `plain` | `plain` (text, trailing blanks trimmed), `vt` (text with escape sequences for colors), `html` (a fragment with inline styles), `grid` (the cell grid as JSON), or `png` (an image, see [`png`](#png)). |
| `-s`, `--scrollback` | switch | Include the history above the screen. |
| `--unwrap` | switch | Join rows the terminal wrapped into one line. |
| `--since SEQ` | string | Only lines that changed after SEQ, after the latest `input`, or since the program's `start`. |
| `--tail N` | int | Only the last N lines. |
| `--region R:C:ROWS:COLS` | string | Only the 1-based rectangle ROW:COL:ROWS:COLS. |
| `--max-bytes N` | int | Cut the text to at most N bytes. |
| `--numbers` | switch | Put each line's row number before it: 1 for the top visible row, 0 and below for history. |
| `--styles` | switch | After the text, print the most common style (`base: ...`) and a line per run of cells styled otherwise, such as `3:5-12 fg=1 bold "ERROR"`. |
| `-o`, `--output FILE` | string | With `--format png`: write the image to FILE (`-` for stdout). |
| `--font NAMES` | comma list | Fonts for the image: built-in names, `default`, `bitmap`, or font file paths. |
| `--font-size N` | int | TrueType font size in pixels. |
| `--scale N` | int | Enlarge the image by a whole factor, 1 to 4. |
| `--palette THEME` | string | Color theme: `default`, `dark`, `kanagawa`, `light`, `xterm`, `solarized-dark`, `solarized-light`, `gruvbox`, `nord`, `dracula`, or `'#fg,#bg'`. |
| `--cursor` | switch | Draw the cursor. |
| `-j`, `--json` | switch | Print the screen and the session's status as JSON. |
| `--group NAME` | string | Show group NAME as a drawn attach shows it, extensions included. |
| `--size WxH` | string, default the front session's size, else `120x40` | With `--group`: the size. |

### png

```
wisp png <session> [FILE.png|-] | png --group NAME [--size WxH] [FILE.png|-]
```

Renders the screen to a PNG image in this process: box drawing, blocks, braille, and Powerline glyphs are drawn, and
emoji come in color. No FILE, or `-`, writes to stdout. The `[png]` section of the config file sets the default fonts,
size, theme, and scale.

| Flag | Type and default | Meaning |
|---|---|---|
| `--group NAME` | string | Render group NAME as a drawn attach shows it. |
| `--size WxH` | string, default the front session's size, else `120x40` | With `--group`: the size. |
| `-o`, `--output FILE` | string | Write the image to FILE (`-` for stdout). |
| `--region R:C:ROWS:COLS` | string | Crop to the 1-based rectangle. |
| `--font`, `--font-size`, `--scale`, `--palette`, `--cursor` | | As for [`view`](#view). |
| `-j`, `--json` | switch | Print the file, size, and screen seq as JSON. |

### wait

```
wisp wait <session>... [conditions] [-t DUR]
```

Blocks until one of the conditions holds, then prints one line: the outcome, the condition that held (its kind and its
position, counting from 0), the session, and its seqs, with `-` for unknown values:

```
met match#0 _sk3m9q2x7a4b5c6d seq=1187 input_seq=1100 hit_seq=-
```

The outcome is `met`, `failed` (a `--fail` condition held), `timeout`, `ended` (the program ended first), or `removed`.
Once the program has ended, the line ends with `exit=CODE`. With `--hit`, a line `hit N ALERTS LINE` follows for each hit
counted. On one session, a `--hit` for an alert the session does not define fails at once with exit code 2 and lists
the alerts it has, instead of waiting out the timeout. After a timeout or an end, the last lines that changed since the latest input go to stderr. Without a
condition, `--since` or `--after-input` alone waits until some line's text changes.

Several sessions, or a pattern, need `--any`: the first session to meet a condition wins.

| Flag | Type and default | Meaning |
|---|---|---|
| condition flags | | See [Condition flags](#condition-flags), including `-t` (default `30s`). |
| `--after-input` | switch | Only what is new since the latest input counts. Not with `--since`. |
| `--since SEQ` | uint | Only what changed after the session seq SEQ counts. |
| output flags | | See [Screen output flags](#screen-output-flags). `--stats` needs a single session. |
| `--any` | switch | Wait on several sessions; the first that meets a condition wins. |
| `-j`, `--json` | switch | Print the wait's result as JSON. |

Exit codes: 0 met (also for `-e` when the program failed); 1 error, or a `--fail` condition held; 2 bad arguments, such
as an unknown `--hit` alert; 3 timeout; 4 the session ended or was removed before a condition held.

### attach

```
wisp attach [<session> | -] | --group NAME [MEMBER]
```

Shows the session in your terminal and keeps it live. By default the view is drawn: wisp paints the session from its own
copy of the screen, with a menu behind the detach key, an optional status bar, boxes that `run --over` starts, and Lua
extensions. The drawn view is the session's writer and fits the session to your terminal; `-r` only watches, and `-f`
takes the writer role from another client. `--raw` passes the program's output through as written instead.

`-` attaches to the session you last detached from on this server. Without a session or group, `attach` opens the
launcher, as a bare `wisp` does. `--group NAME` shows a group with its extensions, MEMBER (or the lowest number) in
front. Outside a terminal, `attach -r` writes the session's output as it comes until the session ends; a writer needs a
terminal. While attached, the bell rings once when another session comes to need you (`bell = false` in `[attach]`
turns this off).

Programs such as vim, neovim, bat, and delta ask the terminal for its colors (OSC 10, 11, 12, and 4) to choose a dark
or a light theme. The session answers them: with `[run] colors` when the session was started with it, else with the
colors of your terminal once a drawn view holding the writer role has learned them (it asks your terminal once), else
with the server's default, light text on a dark background. The drawn view never lets your terminal answer too; a
`--raw` attach passes the queries through unless `filter_queries` is on, so the program may then get two answers.

| Flag | Type and default | Meaning |
|---|---|---|
| attach flags | | See [Attach flags](#attach-flags). Short forms here: `-r` read-only, `-f`/`--force` take the writer role, `-k` key, `-q` quiet. |
| `--double-tap MODE` | string, default `send` | Drawn view: what the detach key does when pressed again in the menu: `send`, `detach`, or `close`. |
| `--pass WHAT` | string, default all | Drawn view: what of the output reaches this terminal: `bell`, `notifications`, `clipboard`, `links`, or `none`. |
| `--alt-screen` | switch | Drawn view: always draw on the alternate screen, leaving the scrollback alone. |
| `--title` | switch | Drawn view: set the window title to the session while attached. |
| `--background-notify` | switch | Drawn view: send a desktop notification when another session comes to need you. |
| `--no-keys` | switch | Drawn view with `-r`: take no key but the detach key. |
| `--group NAME` | string | Show group NAME in a drawn view. |
| `--end-with SESSION` | string | With `--group`: end when SESSION ends, with its exit code. |
| `--stay-on-ended` | switch | With `--group`: keep a member that ended in front, with its last screen and its end in the bar, until it is started again or removed, instead of moving to a running member or ending when none runs. The view ends once the last member is removed. |
| `--quiet-detach` | switch | Print nothing on detach, as `-q` does. |

Exit codes (different from other commands): 0 detached; N the program exited with N (128+n when signal n ended it); 1
an error, or with `--raw` the writer role was taken; 2 bad arguments, or a writer outside a terminal; 4 the session was
removed or lost.

### sweep

```
wisp sweep <session> -s SIZES [options] | sweep -s SIZES [options] -- <cmd...>
```

Resizes the session through many sizes and reports, for each, what the program drew and where the texts given with
`--find` sit. It judges nothing; the report ends with what it did not check. The sweep attaches as the writer labelled
`sweep`, so the session gets its size back however the sweep ends. An attached writer refuses the sweep (exit 5), and so
do viewers unless `-f`.

SIZES is `WxH`, where either side can be a range `A..B` taken every `--step` cells: `60..160x40`, `80x10..50`, or
several separated by commas, `80x24,120x40`. At most 256 sizes. With `-- CMD`, the sweep runs CMD in a session of its
own, waits until its screen settled (or showed `--match`), sweeps it, and removes it afterwards.

| Flag | Type and default | Meaning |
|---|---|---|
| `-s`, `--sizes SIZES` | string | The sizes, in order. |
| `--step N` | int, default 1 | Cells between the sizes of a range. |
| `--find NAME=TEXT` | repeatable | Report where TEXT sits, as the column NAME. |
| `--icase` | switch | Finds ignore the case of ASCII letters. |
| `--settled DUR` | duration, default `300ms` | How long the screen stays quiet to count as drawn. |
| `-t`, `--timeout DUR` | duration, default `5s` | Deadline per size. |
| `--save DIR` | string | Write `WxH.txt` per size into DIR, which is created (mode 0700) when missing. |
| `--png` | switch | With `--save`: also render `WxH.png`. |
| `--min-size WxH` | string, default `20x5` | Allow sizes down to WxH. |
| `-f`, `--force` | switch | Sweep although viewers watch. |
| `--match TEXT` | string | With a command: wait for TEXT before the sweep instead of a settled screen. |
| `-C`, `--cwd DIR` | string | With a command: where it runs. |
| `--refine` | switch | Also sweep between neighbouring sizes whose results differ, until the edge is exact. |
| `--max-time DUR` | duration, default `90s`, at most `1h` | Stop after DUR, go back to the starting size, and report. |
| `-j`, `--json` | switch | Print the report as JSON. |

Exit codes: 0 the sweep finished, or `--max-time` ran out; 1 error, interference, a command that never got ready, or a
sweep stopped early; 2 bad arguments; 4 the program ended; 5 refused.

### commands

```
wisp commands <session> [N]
```

Prints the commands a session's shell ran: the last N, or all the session keeps. A shell that prints OSC 133 marks
reports each command line, its output, exit code, and directory. Without marks, wisp guesses commands from lines that
look like prompts, and those have no exit code. Each entry is a line with the number, the exit code (`-` when none was
reported, `?` for a guessed command), the duration, and the command, followed by the indented output.

| Flag | Type and default | Meaning |
|---|---|---|
| `--after N` | uint | Only commands numbered above N. |
| `--raw` | switch | Write each command's output as captured. |
| `-j`, `--json` | switch | Print `{"commands": [...]}`. |

## Groups, recordings, and the server

### alert

Alias: `alerts`. An alert watches a session's screen for a text, matching lines as `wait -m` does; a line that comes to
show it is a hit. A hit marks the session with `!` in `list` until `ack`, appears in `events`, places a mark in an active
recording, and is what `wait --hit NAME` waits for. Each line fires once.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `alert list` | `wisp alert list [<session>...]` | Lists the alerts of sessions, all sessions by default. | `-j`, `--json` |
| `alert add` | `wisp alert add <session> NAME=TEXT` | Adds an alert, or replaces the one with that name. | `--icase`, `--regex` (TEXT is RE2), `-j` |
| `alert remove` | `wisp alert remove <session> NAME` | Removes an alert. Alias `rm`. | none |

### record

A session records into one file at a time, which the server writes: asciicast v2 (`FILE.cast`, playable with `play` and
asciinema) or a trace (`FILE.trace`, with output, input, resizes, marks, and modes at exact timing).
Without a FILE the server numbers the files in its recording directory, `~/.local/state/wisp/recordings` (see
[Files and directories](#files-and-directories)), which it creates with mode 0700 on first use. A FILE elsewhere is
for your own commands on this machine only: clients that connect over the network or with a token record only inside
the recording directory, whatever their token allows, and neither `..` nor a symbolic link leads out of it.

Every recording, whoever started it, ends when it grows to 1 GiB (`[daemon] record_max`): the file gets a last mark,
`recording limit reached`, the recording reports reason `limit` and a recording event, and the session runs on. While
the files in the recording directory hold 8 GiB or more (`[daemon] record_quota`; each file counts for at least
4 KiB), new recordings into it are refused with "the recording directory holds N bytes, at or over its quota of Q";
remove old recordings to make room. The daemon counts the directory when it starts and again every three minutes,
and adds each recording file as it closes, so checking the quota never holds up a session. Files you remove leave
the count at the next count; a refusal asks for one when the last is over half a minute old, so retry shortly after
making room. The quota stops new recordings; it does not cut short those that run, so the directory can grow past
it by what they still write, each up to `record_max`. Sessions started by an earlier wisp
that set no limits keep recording without them until they are started again.

Input is recorded as typed, also keys typed into full-screen programs. A line that looks like a secret is marked as a
suspected secret with the prompt it answered: one typed while the terminal hid input (sudo and ssh password prompts, on
Linux and macOS), or one typed without echo at a prompt that asks for a password, passphrase, PIN, OTP, token, secret,
or verification code (also on Windows and behind ssh). `play --input` masks marked lines unless `--reveal-secrets`.
`--secrets seal` stores them encrypted to an auditor's public key from `record keygen`, so only the private key opens
them, and `--secrets drop` leaves them out. A server can require these: `seal_key`, `record_secrets`, and
`record_input` in the `[daemon]` section of the config file, or the `daemon run` flags, set a policy no recording
may lower, and while one is set only owners may stop a recording. Any rule can be fooled, since a program can fake a password prompt; with
`drop` such input escapes the recording, so strict audits use `mark` or `seal`. Lines the program printed nothing for
are marked unechoed. A `do --secret` is never recorded. The marks are listed in the API reference, section 6.6. Inside
a terminal multiplexer, as behind ssh, only the prompt pattern finds secrets. `record live` follows the same rules and takes
`--secrets` and `--seal-key` too: sealed lines cross the network only encrypted.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `record status` | `wisp record status <session>` | Shows the active recording and the completed files. | `-j` |
| `record start` | `wisp record start <session> [FILE] [conditions] [--max DUR]` | Starts recording into FILE (relative to your directory), or into the server's recording directory without FILE. Conditions and `--max` stop the recording on the server. | See below. |
| `record mark` | `wisp record mark <session> LABEL` | Places a labelled mark into the recording. | `-j` |
| `record rotate` | `wisp record rotate <session>` | Seals the current file and continues in a new one. | `-j` |
| `record stop` | `wisp record stop <session>` | Stops the recording and says how it stopped. | `-j` |
| `record keygen` | `wisp record keygen FILE` | Writes a new private seal key to FILE (mode 0600) and its public key to FILE.pub, and prints the public key. | none |
| `record live` | `wisp record live <session> [FILE\|-]` | Receives the live recording stream and writes FILE here (stdout for `-` or nothing), until the session ends, `--max` passes, or you interrupt it. Works with any server, also a remote one; the server writes nothing to disk. A slow disk or link loses nothing up to the server's live retention (`on_slow` `retain`); past it the recording skips ahead and marks the place `gap: output lost`. | `--format`, `--input`, `--secrets MODE`, `--seal-key KEY`, `--passwords` (with `--input`), `--max DUR` |

`record start` flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `--format FMT` | string, default from FILE's extension, else `cast` | `cast` or `trace`. |
| condition flags | | See [Condition flags](#condition-flags), without `--fail` and `-t`. |
| `--max DUR` | duration | Stop after DUR. |
| `--input` | switch | Record input in a cast too (a trace always has it). |
| `--secrets MODE` | string, default `mark` (`seal` when the server has a seal key) | What happens to suspected secrets: `mark`, `seal`, or `drop`. |
| `--seal-key KEY` | string | Seal suspected secrets to this public key, or to the key in this file. |
| `--secret-prompt RE` | string | The RE2 a prompt asking for a secret matches, instead of the default. |
| `--passwords` | switch | Record every line as typed, without secret marks. |
| `--rotate-bytes N` | int | With cast: seal the file and start the next whenever it grows past N bytes. |
| `-j`, `--json` | switch | Print the recording's state as JSON. |

### play

```
wisp play FILE
```

Plays an asciicast v2 recording or a trace in your terminal with its timing. Escape sequences that make a terminal
answer, clipboard writes, and other control strings are removed, so a recording from someone else cannot type into your
terminal. While playing, Space pauses and resumes, `n` skips to the next mark, and `q` or Ctrl-C quits. `play` needs no
server.

| Flag | Type and default | Meaning |
|---|---|---|
| `--speed N` | float, default 1 | Play N times as fast (above 0). |
| `--max-pause DUR` | duration | Shorten longer pauses to DUR. |
| `--from WHEN` | string | Start at a time (`30s`, `1m30s`) or after the first mark matching TEXT. |
| `--markers` | switch | List the recording's marks and exit. |
| `--raw` | switch | Play the recording unchanged, control strings included. |
| `--input` | switch | List what was typed and exit: time, text, and marks. Suspected secrets show as `●●●●` with their prompt. |
| `--reveal-secrets` | switch | With `--input`: show the text of suspected secrets. |
| `--key FILE` | string | With `--input`: open sealed secrets with the private key in FILE. |
| `-j`, `--json` | switch | With `--markers` or `--input`: print JSON. |

### group

Alias: `groups`. A group is a label on sessions (`run --group NAME` makes members named `GROUP/MEMBER`) plus topics on
the server, through which a controller and the group's displays talk. A push is retained state every display receives, a
call expects one reply, and an emit is an event that displays send to controllers and observers. A group declared with
`group apply` also lists the commands its members run, and its policy.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `group list` | `wisp group list` | Lists the groups. Alias `ls`. | `-j` |
| `group show` | `wisp group show NAME` | Shows one group. | `-j` |
| `group apply` | `wisp group apply NAME [-f FILE] [--member M=CMD]...` | Makes the group match a spec, creating it if needed: members the spec no longer lists are stopped and removed, and listed members that do not run are started (unless marked `later`). | `-f`, `--file FILE` (a GroupSpec as JSON, or TOML when the name ends in `.toml`; `-` reads stdin); `--member M=CMD` (repeatable; CMD is split at spaces); `-j` |
| `group new` | `wisp group new NAME [--script FILE]... [--allow KEY=VALUE]... [--clipboard] [--requires FEATURE]...` | Makes a group without a start file. Script files are read once and kept as the group's extensions. Fails when the group exists, unless `--if-exists`. | See below. |
| `group script` | `wisp group script NAME FILE...` | Replaces the group's extensions with the files; attaches that show the group load them again. | `-j` |
| `group reduce` | `wisp group reduce NAME KEY=VALUE...` | Lowers policy values (the keys of `group new --allow`; `clipboard=off` turns the clipboard off). A value that would raise one fails and changes nothing. | `-j` |
| `group push` | `wisp group push NAME TOPIC [JSON]` | Sends JSON (the argument, or stdin) as the newest state of TOPIC to the group's displays. | none |
| `group call` | `wisp group call NAME TOPIC [JSON]` | Calls the display that holds the group's keyboard and prints its reply. | `-t`, `--timeout DUR` (default `10s`) |
| `group watch` | `wisp group watch NAME` | Prints what the group's displays emit, and who is connected. | `--count N` exits after N lines |
| `group remove` | `wisp group remove NAME` | Removes a group and its sessions. Alias `rm`. | `-f`, `--force` stops running members first |

`group new` flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `--script FILE` | repeatable | A Lua extension FILE for the group's attaches. |
| `--allow KEY=VALUE` | repeatable | What the scripts may do. Keys, values lowest first: `start` (`none`, `listed`; default `listed`), `read` (`none`, `screen`; default `screen`), `type` (`none`, `prompt`, `keys`, `free`; default `free`), `manage` (`none`, `remove`; default `remove`), and `clipboard` (`on` or `off`, the same as `--clipboard`). |
| `--clipboard` | switch | Let the members write the clipboard. |
| `--requires FEATURE` | repeatable | A feature the scripts need. |
| `--if-exists MODE` | string, default `fail` | When the group exists: `fail`, `keep` (use it as it is), or `replace` (stop and remove its sessions, and make it anew). |
| `-j`, `--json` | switch | Print the group as JSON. |

### script

`attach --script FILE` and `attach --group NAME` run Lua 5.4 extensions in the drawn view. Extensions draw bands beside
the sessions and layers over them, bind keys and actions, and talk to the group's topics. They have the `base` (without
`dofile`, `loadfile`, `collectgarbage`, or binary chunks), `string`, `table`, `math`, `utf8`, and `coroutine`
libraries, `os.clock` and `os.time`, and no `io`, `package`, or `debug`.

Each callback (an event handler, an action, a timer, a draw function) may run for 50 ms of wall time, 50 million VM
steps, and 32 MiB of memory; `pcall` cannot catch the abort, and three aborts within 10 seconds disable the extension.
Time a callback spends waiting for the server in its own coroutine is free; waiting inside a nested coroutine or a draw
function counts. Two rules differ from standard Lua: `setmetatable` installs a sealed copy of the metatable without
`__close` and `__gc` (`getmetatable` still returns the original, and `__index`, `__newindex`, and `__call` added to the
original later still work, but other metamethods added later do not), and at most 64 coroutines stay alive.
[extensions.md](extensions.md) describes the whole extension API.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `script check` | `wisp script check FILE...` | Compiles each FILE (`FILE,MODULE.lua,...` for an extension with modules) as the drawn view would, without running it. Exits 0 when all compiled, 1 when one failed. Needs no server. | `-j` |

### daemon

Alias: `server`. The server owns the sessions. Every session command starts it when it cannot reach one, so you run it
by hand only under a supervisor, for debugging, or to serve on the network. Sessions live in holder processes that
outlive the server: a server that stops without stopping them (`stop --keep`, `upgrade`) is followed by one that adopts
them.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `daemon status` | `wisp daemon status` | Shows the server's state without ever starting one. Exits 1 with `no server is running` when none answers. Alias `diag`. | `-j` prints the discovery document and diagnostics |
| `daemon start` | `wisp daemon start` | Starts the default server in the background unless it runs, and prints its state. Refuses with `--socket` or `WISP_SOCKET`. | `-j` |
| `daemon run` | see below | Runs the server in the foreground. | see below |
| `daemon upgrade` | `wisp daemon upgrade` | Stops the default server without stopping its sessions and starts it again from this binary, which adopts them. Holders keep their own code; `sessions upgrade` switches them. Refuses with `--socket` or `WISP_SOCKET`, and with `--remote` or `WISP_REMOTE` (upgrade a remote server where it runs). | `-j` |
| `daemon stop` | `wisp daemon stop [--keep \| --reset] [--if-idle] [--all]` | Asks the server to stop every running session and exit, then waits until it is gone (exit 3 after 30s). With no server running it says so and exits 0; it never starts one. Alias `shutdown`. | see below |

#### daemon run

```
wisp daemon run [--socket PATH] [--persist] [--keep-ended DUR] [--ready-fd FD]
                [--listen ADDR [--tls MODE] [--cert F --key F] [--token-file F] [--no-auth]]
```

Runs the server in this process until it is interrupted or stopped. Without `--socket` it serves the default local
socket, and fails with "another manager holds the realm" while a server already runs there; stop that one first with
`wisp daemon stop --keep`, which leaves the sessions running for this server to adopt. Adopted sessions come under
this server's recording policy where it is stricter than theirs (see below). With `--socket PATH` (or
`WISP_SOCKET`) it serves PATH instead and keeps its own realm next to it, so it never
competes with the default server.

A server starts clean: it deletes the ended sessions earlier runs kept. `--persist`, or `persist = true` in the
`[daemon]` section of the config file, keeps ended sessions with their final screens across restarts, in the state
directory. Sessions that still run when the server stops are not saved; their holders keep them running for the next
server (with `--socket`, the next `daemon run` on the same PATH). When the config file cannot be read, `daemon run` logs a warning and keeps what earlier runs kept.

The server removes an ended session 8 hours after its program ended, as `wisp remove` would, so events streams see it
go. Locked sessions are removed too, with their locks. The time counts from when the program ended, also for sessions
kept across a restart, so a server that starts later removes the overdue ones at once; a kept session without a recorded
end time counts from when it was saved, or else from when a server first loaded it. `--keep-ended DUR`, or `keep_ended` in the `[daemon]` section (which also applies to
the server that commands start on demand), sets another time; `off` keeps ended sessions until they are removed.

`--listen ADDR` also serves the API and the web dashboard over TCP for other machines, for example `0.0.0.0:8443`.
Every request there needs a credential: a token, or the browser login that `wisp web` makes. The daemon token reaches
open sessions and starts programs; locked sessions need their own tokens.

- TLS: `--tls auto` (the default) turns TLS on unless ADDR is a loopback address. `--tls off` sends everything, tokens
  included, in the clear.
- Certificates: without `--cert` and `--key`, the server generates an ECDSA key and a self-signed certificate in its
  state directory (`key.pem` and `cert.pem`), and logs the key's pin (`pin=sha256:...`). The key is kept, so the pin
  stays the same across restarts. Clients trust it with `wisp remote add --pin`. With `--cert` and `--key`, the server
  uses that pair; give both or neither.
- Tokens: `--token-file F` adds the content of F as a daemon token at start, replacing the token an earlier
  `--token-file` added, so rotating the file revokes the old token. By default the server accepts only tokens in the
  format wisp generates (`wtk_` followed by 52 lowercase base32 characters); `--weak-tokens` also accepts secrets you
  chose yourself. The CLI has no command that makes a daemon token, so generate one, for example with
  `printf 'wtk_%s\n' "$(head -c 32 /dev/urandom | base32 | tr -d '=\n' | tr A-Z a-z)" > token`.
- `--no-auth` lets requests without a credential through with the daemon token's authority, which includes running
  commands as you. Use it only on a trusted network.

| Flag | Type and default | Meaning |
|---|---|---|
| `--socket PATH` | string | Listen on PATH (`WISP_SOCKET`). |
| `--persist` | switch | Keep ended sessions across server restarts (`[daemon] persist`). |
| `--keep-ended DUR` | string, default `8h` | Remove ended sessions this long after they ended; `off` keeps them until removed (`[daemon] keep_ended`). |
| `--ready-fd FD` | int, default -1 (off) | Write `ready` and a line break to the inherited file descriptor FD once listening, for supervisors. |
| `--listen ADDR` | string | Also serve the API and web UI on TCP address ADDR. |
| `--tls MODE` | string, default `auto` | TLS on the network listener: `auto` (off on loopback), `on`, or `off`. Needs `--listen`. |
| `--cert FILE` | string | The network listener's certificate chain (PEM). Needs `--listen` and `--key`. |
| `--key FILE` | string | The network listener's private key (PEM). Needs `--listen` and `--cert`. |
| `--token-file FILE` | string | Add the content of FILE as a daemon token. Needs `--listen`. |
| `--no-auth` | switch | Let network requests without a credential through (unsafe). Needs `--listen`. |
| `--weak-tokens` | switch | Accept human-chosen token secrets, which are easier to guess. |
| `--seal-key KEY` | string | Every recording seals suspected secrets to this public key, or to the key in this file (`[daemon] seal_key`). |
| `--record-secrets MODE` | string | The weakest secrets mode recordings may use: `drop`, `mark`, or `seal` (`[daemon] record_secrets`). |
| `--record-input` | switch | Every cast recording records typed input (`[daemon] record_input`). |

These three set the server's recording policy, which clients cannot lower: a recording or live stream that asks for
less is refused, and only the owner role may stop a recording while it is set. The policy also reaches the sessions
the server adopts from an earlier one: each keeps the stronger floor and only the secrets modes both policies allow
(where they cannot both hold, this server's rules win), across respawns and upgrades; a later server with a weaker
policy does not lower it. A recording running at adoption that records less or uses a mode no longer allowed
continues under the new policy in a new segment, or stops when it cannot; a live recording stream that would record less ends, and its client opens it again. Holders from before
this version keep their own policy, which the server logs. A server whose config file may set
the policy but does not load refuses to start.

#### daemon stop

`--keep` stops only the server: the sessions keep running in their holders, and the next server adopts them. `--reset`
also removes every session and group first, kept ended sessions included, so the next server starts with nothing and
numbers sessions from 1 again; it leaves locked sessions and groups alone, and leaves the session it runs in (and that
session's group) for the shutdown to stop. `--all` first stops every server this user
started with `daemon run --socket` (wisp keeps a list of them in its state directory and forgets those that no longer
answer), then this one.

| Flag | Type and default | Meaning |
|---|---|---|
| `--keep` | switch | Leave the sessions running for the next server. |
| `--if-idle` | switch | Refuse unless no session runs and no stream is open. |
| `--reset` | switch | Remove every session and group first, kept ones included. Not with `--keep` or `--if-idle`. |
| `-j`, `--json` | switch | Print the result as JSON. |
| `--all` | switch | First stop every server this user started on an explicit socket. |

### sessions

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `sessions upgrade` | `wisp sessions upgrade` | Makes each running session's holder replace its own code with the installed binary, keeping the program, its terminal, and its screen (Linux and macOS; on Windows holders keep their code until their session is respawned). Holders upgrade one after another, and the first that fails or falls back stops the run. Prints a line per holder. Exits 0 when every holder upgraded (or none runs), 1 otherwise. Never starts a server. | `-j` |

Install the new binary first, then run `wisp daemon upgrade` for the server and `wisp sessions upgrade` for the holders.

### token

Alias: `tokens`. A locked session accepts only clients that present one of its tokens. Each token has a role: `watch`
(see), `suggest` (watch, plus proposing input and the group's topics), `operate` (type, resize, stop), or `own` (everything, tokens
included). Servers without the `locks` feature refuse these commands. Present tokens to the server with `WISP_TOKEN` or
`WISP_TOKENS`.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `token list` | `wisp token list <session>` | Lists a session's tokens, never their secrets. | `-j` prints `{"tokens": [...]}` |
| `token add` | `wisp token add <session> LABEL ROLE` | Generates a token, adds it to the session with ROLE, and prints the secret on stdout, once. The server keeps only a hash. | `--ttl DUR` makes the token expire DUR after it was added; `--assistant` marks it as an assistant's, so input with it always waits for people. |
| `token remove` | `wisp token remove <session> LABEL` | Removes a token; streams opened with it end. Alias `rm`. | none |

### web

```
wisp web [--no-open]
```

Opens the web dashboard in your browser, already logged in. It asks the server for a single-use login code for the
server's loopback web listener (opened on 127.0.0.1, on a free port, on first use), writes a page that posts the code
into a private file, and opens that file. The browser is then logged in with the daemon token's authority. The code
never appears in a URL or on a command line, and it is valid once, for one minute. The next run of `web` removes the
pages of earlier runs whose codes have expired. Like other session commands, `web` starts the server when none runs.

| Flag | Type and default | Meaning |
|---|---|---|
| `--no-open` | switch | Print the login page's path instead of opening it. |

### remote

Remote servers are servers on other machines that listen on the network (`daemon run --listen`). `--remote NAME` (or
`WISP_REMOTE`) makes any command talk to one. The list lives in `remotes.toml` beside the default config file (also with `--config`) and holds
no secrets: a remote names the file or environment variable its token comes from. A server's key is trusted only
explicitly: by a `--pin` from its log, by a certificate that verifies against the system's certificate authorities, by
confirming the key shown at a prompt, or with `--trust-first-use`.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `remote add` | `wisp remote add NAME URL [--pin PIN] [--token-file F \| --token-env VAR] [--trust-first-use] [--yes]` | Adds or replaces a remote and trusts its key. URL must be `https://host:port` (plain `http` only for loopback addresses), without a path. | see below |
| `remote list` | `wisp remote list` | Lists the remotes with their URL, pin, and token source. Alias `ls`. | `-j` prints `{"remotes": {...}}` |
| `remote remove` | `wisp remote remove NAME` | Forgets a remote. Alias `rm`. | none |
| `remote trust` | `wisp remote trust NAME [--pin PIN] [--trust-first-use] [--yes]` | Checks the key the remote's server presents now and stores its new pin, after the server's certificate changed. | `--pin`, `--trust-first-use`, `-y` as for `add` |

`remote add` flags:

| Flag | Type and default | Meaning |
|---|---|---|
| `--pin PIN` | string | The server's key must have this pin (`sha256:...`, from its log). |
| `--token-file F` | string | Present the token in file F (mode 0600; a relative path is relative to the remotes file's directory). Not with `--token-env`. |
| `--token-env VAR` | string | Present the token in environment variable VAR. |
| `--trust-first-use` | switch | Trust whatever key the server presents now. |
| `-y`, `--yes` | switch | Do not ask; fail unless `--pin`, `--trust-first-use`, or a certificate authority decides. |

`--remote` takes a stored name (also written `@name` or `name:`) or an `https://` URL. A URL that matches a stored
remote uses that remote's pin and token; any other URL must have a certificate that verifies against the system's
certificate authorities.

## Other

### config

The config file is TOML; see [Config file](#config-file) for its location and every setting.

| Command | Usage | What it does | Flags |
|---|---|---|---|
| `config path` | `wisp config path` | Prints the config file's path. Fails when no file is read (an empty path). | `--all` prints every location that is looked at |
| `config show` | `wisp config show` | Prints the settings in effect, with environment overrides. | `-j` |
| `config init` | `wisp config init` | Writes a config file with every setting commented out, and prints its path. Alias `create`. | `-y`, `--yes` replaces an existing file, keeping the old one as `config.toml.YYYYMMDD-HHMMSS.bak` |
| `config edit` | `wisp config edit` | Opens the config file in an editor: `--editor`, else `WISP_EDITOR`, `VISUAL`, `EDITOR`, then `sensible-editor`, `editor`, `nano`, `vim`, or `vi` (Notepad on Windows). The file must exist. | `--editor CMD` |
| `config validate` | `wisp config validate` | Checks the config file without changing anything. | none |

### completion

```
wisp completion bash|zsh|fish|powershell
```

Prints a completion script for the shell. Session arguments complete with the names and numbers of sessions; completing
never starts a server.

```sh
eval "$(wisp completion bash)"
wisp completion zsh > "${fpath[1]}/_wisp"
wisp completion fish | source
wisp completion powershell | Out-String | Invoke-Expression
```

### version

```
wisp version
```

Prints the version, the commit, the platform, and the built-in font pack, such as
`wisp dev (unknown, linux-amd64, fonts small)` for a build without version information. `wisp -V` does the same. Needs
no server.

| Flag | Type and default | Meaning |
|---|---|---|
| `-j`, `--json` | switch | Print the version and capabilities as JSON, including the API version and the built-in default limits (not those of a running server). |

### help

```
wisp help [command|topic]
```

Shows help for a command, or one of the topics `conditions`, `env`, `config`, and `agent`. `wisp help agent` prints the assistant
guide as plain Markdown.

### Hidden commands

These commands keep older command names working. They do not appear in `wisp help`.

| Command | Same as | Flags |
|---|---|---|
| `wisp shutdown` | `wisp daemon stop` | `--if-idle`, `-j` |
| `wisp diag` | `wisp daemon status` | `-j` |
| `wisp llm-skill` | `wisp help agent` | none |

The `wisp` binary is also started in internal roles, as the manager and as session holders. Those processes carry a
`WISP_ENTRY` environment variable or a first argument starting with `__wisp-`; they are not meant to be started by hand.

## Exit codes

Most commands use the same codes, so a script can tell a timeout from an ended program from a refused input:

| Code | Meaning |
|---|---|
| 0 | Success; for waits, the condition was met. |
| 1 | A runtime error, or a `--fail` condition held. |
| 2 | Bad arguments (unknown flag, missing argument, invalid value), or a request the server rejected as malformed. `wisp` prints `Run 'wisp CMD --help' for usage.` |
| 3 | A wait timed out, or `daemon stop` waited 30s for the server to exit. |
| 4 | The session ended or was removed before the condition held. |
| 5 | A guard refused the input, so nothing was typed. |
| 128+N | The command was interrupted by signal N (for example 130 for Ctrl-C). A second signal exits at once. |

A few commands differ, and their sections say how: `attach` (and `start`, `run -a`, and `respawn -a` once attached)
exits with the program's exit code; `run --over` exits with the box program's code, 3, or 4; `events` exits 3 or 4 only
with `--count`; `sweep` exits 5 when it is refused; `daemon status` exits 1 when no server runs.

## Environment variables

Flags override environment variables, and environment variables override the config file.

| Variable | Meaning |
|---|---|
| `WISP_SOCKET` | The server's socket or named pipe. Commands never start a server then. |
| `WISP_REMOTE` | A remote server's name or URL, used when no socket is set (see [`remote`](#remote)). |
| `WISP_CONFIG` | The config file. An empty value reads no file. |
| `WISP_TOKEN` | A token to present on every request. |
| `WISP_TOKENS` | Several tokens, separated by spaces, commas, tabs, or line breaks. |
| `WISP_SIZE` | The default terminal size for `run` and `sweep -- CMD` (WxH). |
| `WISP_SCROLLBACK` | The default history memory for `run` (`8M`, `1G`, ...). |
| `WISP_KEY` | The attach detach key (`^Q`, `<C-a>`, `Ctrl-b`). |
| `WISP_START` | The start file of `start` and `do --use`. An empty value reads none. |
| `WISP_EDITOR` | The editor of `config edit` and of `start` when a step fails, before `VISUAL` and `EDITOR`. |
| `WISP_ASSISTANT` | `1`, `true`, `yes`, or `on` marks input from `key`, `type`, `paste`, and `do` as an assistant's. |
| `WISP_SESSION` | Set inside sessions to the session's id. The CLI uses it to keep you from attaching a session to itself, and `daemon stop --reset` leaves that session for the shutdown. |
| `XDG_CONFIG_HOME`, `XDG_STATE_HOME`, `XDG_RUNTIME_DIR`, `HOME` | Where the config file, the state directory, and the server's socket live (see [Files and directories](#files-and-directories)). On Windows, `APPDATA` and `LOCALAPPDATA`. |
| `SHELL`, `PAGER` | The drawn view starts new shell sessions with `$SHELL` (else `sh`; `COMSPEC` on Windows) and pages a session's history with `$PAGER` (else `less -R`; `more` on Windows). `start --record` runs `$SHELL` by default. |
| `TERM`, `COLORTERM`, `TMUX` | The drawn view reads them to learn which colors your terminal shows (see `[attach] colors`). |
| `NO_COLOR` | The drawn view uses its mono look, as with `[attach] theme = "mono"`. Plain command output has no colors anyway. |

`run` does not pass `WISP_SOCKET`, `WISP_CONFIG`, `WISP_TOKEN`, `WISP_TOKENS`, or your own `WISP_SESSION` to the program
it starts.

## Config file

The config file is TOML, and only the CLI reads it; the server never does. `wisp` reads it from `--config PATH`, else
from `WISP_CONFIG`, else from `$XDG_CONFIG_HOME/wisp/config.toml` (`~/.config/wisp/config.toml`; on Windows
`%APPDATA%\wisp\config.toml`). An empty `--config` or `WISP_CONFIG` reads no file. A missing default file counts as
empty, but a missing file named by `--config` or `WISP_CONFIG` is an error. On Unix, `wisp` refuses a file that group or
others may write. Unknown keys and bad values fail with the key's name; `wisp config validate` checks the file.

`wisp config init` writes a template with every setting commented out. The settings:

| Key | Type | Default | Meaning |
|---|---|---|---|
| `[run] size` | string `WxH` | `120x40` | Default terminal size of `run`; `WISP_SIZE` overrides it. |
| `[run] scrollback` | string | the server's default | Default history memory of `run`, in bytes or with `K`, `M`, or `G`; `WISP_SCROLLBACK` overrides it. |
| `[run] detached_idle` | duration | no limit | Stop sessions after this long without a viewer or writer. |
| `[run] max_lifetime` | duration | no limit | Stop sessions this long after their program started. |
| `[run] colors` | string | empty | The default colors sessions of `run` report when a program asks (OSC 10, 11, 12): a theme name (`light`, `dark`, `solarized-light`, and the others `[png] theme` takes) or `#fg,#bg`. Empty leaves it to the drawn view, which tells the session the colors of your terminal, and else to the server's light text on dark (`#dcd7ba` on `#1f1f28`). Set it only to pin the colors: it wins over the terminal's. |
| `[alerts] NAME` | string, or a table | none | An alert every `run` adds unless `--no-default-alerts`. A string is the text; a table is `{ match = "...", regex = true, icase = false }`. |
| `[attach] key` | string | `^Q` | The detach key; `WISP_KEY` overrides it. |
| `[attach] raw` | bool | `false` | Pass output through instead of drawing it. |
| `[attach] menu` | string | `session` | Drawn view: `off` (the key detaches at once), `session`, or `full`. |
| `[attach] bar` | string | `auto` | Drawn view: the status bar. `auto` shows it while it has something to say: always for a group or a production session, and while a recording runs, input is hidden, another client types, a note waits, or other sessions need you. `always` or `off`. |
| `[attach] bar_position` | string | `bottom` | Drawn view: where the bar shows: `bottom`, `top`, or `pill`, a small pill at the bottom right that takes no row (so the session keeps the whole window) and grows to say what the bar would while there is news. |
| `[attach] double_tap` | string | `send` | Drawn view: the detach key pressed again in the menu: `send`, `detach`, or `close`. |
| `[attach] pass` | string | `bell,notifications,clipboard,links` | Drawn view: what of the output reaches your terminal. |
| `[attach] alt_screen` | bool | `false` | Drawn view: always draw on the alternate screen. |
| `[attach] title` | bool | `false` | Drawn view: set the window title to the session. |
| `[attach] bell` | bool | `true` | Drawn view: ring the bell once when another session comes to need you. |
| `[attach] background_notify` | bool | `false` | Drawn view: also send a desktop notification then. |
| `[attach] esc_aside` | bool | `true` | Drawn view: Esc sets an open box aside. `false` sends Esc to the box's program (vim, fzf); the detach key and the menu still set the box aside. |
| `[attach] assistant_accept` | string | `F9` | Drawn view of one session: the key that types an assistant's open suggestion; a function key, a Ctrl chord (`Ctrl-G`), or `off`. A key that is the detach key is not bound. |
| `[attach] assistant_dismiss` | string | `F10` | Drawn view of one session: the key that dismisses the suggestion, as above. |
| `[attach] assistant_pause` | string | `F12` | Drawn view of one session: the key that pauses and resumes the session's assistants, as above; `off` leaves the key to the program. |
| `[attach] filter_queries` | bool | `false` | Strip terminal queries from the output. |
| `[attach] on_slow` | string | `resync` | `resync`, `end`, or `retain` when your terminal reads too slowly (see `--on-slow`). |
| `[attach] history` | int | `10000` | Rows of history to write before the screen, 0 to 100000; 0 writes none. |
| `[attach] theme` | string | `auto` | Drawn view: the look of the bar, menus, panels, and box frames. `auto` follows your terminal's background (dark until it answers), `dark`, `light`, or `mono` (bold, underline, and inverse only; `NO_COLOR` does the same). Colors come down to what your terminal shows (24-bit, 256, or 16 colors). |
| `[attach] colors` | string | `auto` | Drawn view: the colors your terminal shows, for the view and for the sessions' own colors, which are brought down to them: `auto` (from `TERM` and `COLORTERM`, raised when the terminal answers the view's query), `truecolor`, `256`, `16`, or `mono`. Over ssh `COLORTERM` often does not arrive; set `truecolor` here when your terminal has it. |
| `[attach] glyphs` | string | `unicode` | Drawn view: `unicode`, `ascii` (frames of `+ - \|`), or `nerd` (Nerd Font icons, which your font must have). The drawn view takes box drawing and block elements as one cell wide; on a terminal set to draw East Asian ambiguous characters two cells wide (such as xterm's `-cjk_width` or VTE's ambiguous width set to wide), a row that holds them in a session's output shifts right until the next redraw. Use `ascii` there: it also shows box drawing and block elements in the sessions' output as `- \| + #`, and places the cursor anew after their other characters that are not plain ASCII. |
| `[attach] motion` | string | `auto` | Drawn view: short one-time movements of what the view draws itself, each within 150 ms: a box unfolds out of the bar's note that announced it, a toast slides in at the top right when another session comes to need you and later shrinks into the bar's counter, and the underline of a group's member tabs glides to the member you switch to. `auto` keeps them on unless the link to your terminal is measured to be slow; `off` shows end states only. Keys never wait for a movement. |
| `[attach] prod_env` | list of strings | `["prod", "production"]` | Drawn view: values of a session's `env` meta key that mark production. A production session shows a colored edge and badge in the bar, keys are held for 300 ms after they move into it, and boxes over it wait to be opened instead of taking the keyboard. |
| `[png] fonts` | list of strings | `["default"]` | Fonts for `png` and `view -f png`. |
| `[png] font_size` | int | `14` | TrueType font size in pixels. |
| `[png] theme` | string | `default` | Color theme (the names `--palette` takes). |
| `[png] scale` | int | `1` | Whole-number enlargement, 1 to 4. |
| `[daemon] persist` | bool | `false` | Keep ended sessions across server restarts. Applies to `daemon run` and to the server that commands start on first use. |
| `[daemon] keep_ended` | string | `8h` | Remove ended sessions, locked ones included, this long after their program ended; `off` keeps them until removed. Applies like `persist`. |
| `[daemon] record_max` | string | `1G` | End any recording that grows to this size (`K`, `M`, `G`), with reason `limit`; the session runs on. `off` removes the cap. Applies like `persist`. |
| `[daemon] record_quota` | string | `8G` | Refuse new recordings into the recording directory while its files hold this much; `off` removes the quota. Applies like `persist`. |
| `[daemon] seal_key` | string | empty | An auditor's public key (`record keygen`) or a file holding it: every recording seals suspected secrets to it. A session keeps the policy the server had when it started. |
| `[daemon] record_secrets` | string | empty | The weakest secrets mode a recording may use: `drop`, `mark`, or `seal`. |
| `[daemon] record_input` | bool | `false` | Every cast recording records typed input. |
| `[client] allow_lower_server` | bool | `false` | Windows: let an elevated wisp use a server that is not elevated. |

An example:

```toml
[run]
size = "160x48"
detached_idle = "30m"

[alerts]
approve = "Do you want to proceed?"
error = { match = "^ERROR", regex = true }

[attach]
key = "^A"
bar = "auto"

[daemon]
persist = true
```

## Files and directories

| Path (Unix) | What it is |
|---|---|
| `$XDG_CONFIG_HOME/wisp/config.toml` (`~/.config/wisp/config.toml`) | The config file. |
| `$XDG_CONFIG_HOME/wisp/start` (`~/.config/wisp/start`) | The start file of `start` and `do --use`. |
| `remotes.toml` beside the default config file | The remotes list: `~/.config/wisp/remotes.toml` on Linux and macOS (or under `$XDG_CONFIG_HOME`), `%AppData%\wisp\remotes.toml` on Windows. On macOS a list an earlier version kept in `~/Library/Application Support/wisp` is used while the new place has none. |
| `$XDG_RUNTIME_DIR/wisp/` (or `$TMPDIR/wisp-UID/`) | The default server's realm: its lock and its socket `manager.sock`. |
| `$XDG_STATE_HOME/wisp/` (`~/.local/state/wisp/`) | The server's state (kept sessions with `persist`, the generated TLS key and certificate) and the CLI's own small state files, such as your token store and the list of servers on explicit sockets. |
| `$XDG_STATE_HOME/wisp/recordings/` (`~/.local/state/wisp/recordings/`) | The server's recording directory: recordings started without a file (`run -r`, `record start` without FILE) go here. The server creates it with mode 0700 on first use. A server on an explicit socket uses `recordings` in its own state directory, `.NAME.realm/state/` beside the socket. |

On Windows, the server's realm and state live under `%LOCALAPPDATA%\wisp`, and the CLI's state under
`%LOCALAPPDATA%\wisp\cli`.
