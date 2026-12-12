# Writing wisp extensions

This guide covers Lua 5.4 extensions in wisp's drawn view, the full-screen picture that `wisp attach` shows.
Hosts that embed wisp can also [draw extensions in Go](embedding.md#native-go-extensions).
Extensions draw bands beside the sessions and layers over them, bind keys and actions, react to what the sessions do,
talk to a group's controllers over topics, and act on the sessions within the limits the group's policy sets. They run
in a sandbox with time and memory budgets, so a broken extension cannot hang the view.

The whole API is the global table `wisp`, plus the objects it hands back: bands, layers, canvases, and the tables passed
to callbacks. This guide describes every name an extension can use. The command-line side (loading, checking, and the
policy flags) is in [cli.md](cli.md#script); the wire types that some calls take, such as conditions and input steps,
are in [api.md](api.md).

## Contents

- [Your first extension](#your-first-extension)
- [Loading an extension](#loading-an-extension): `--script`, modules, a group's extensions, `wisp script check`
- [How an extension runs](#how-an-extension-runs): callbacks, waiting, redraws, failures
- [The sandbox](#the-sandbox): libraries, budgets, limits, the two Lua deviations
- [The keyboard and the policy](#the-keyboard-and-the-policy): which calls need what
- [Fields of the wisp table](#fields-of-the-wisp-table): `api`, `group`, `state`, `keyboard`, `allow`
- [Utilities](#utilities): `has`, `now`, `width`, `truncate`, `icon`, `match`, `array`, `require`
- [Events and timers](#events-and-timers): `on`, `after`, `every`
- [Actions and keys](#actions-and-keys): `action`, `actions`, `bind`
- [Members](#members): `members`, `status`, `boxes`
- [Acting on members](#acting-on-members): `screen`, `scrollback`, `input`, `wait`, `start`, `respawn`, `stop`,
  `remove`, `ack`, `suggest`, `pause`, `reduce`
- [Topics](#topics): `pushed`, `emit`, `call`
- [Drawing](#drawing): `window`, `area`, `band`, `layer`, surfaces, canvases, tones, icons, `box_frame`
- [Placing and focusing members](#placing-and-focusing-members): `place`, `unplace`, `focus`, `focused`, `pass_key`
- [The built-in extensions](#the-built-in-extensions): layout, rail, box frames, assistant, launcher
- [The launcher table](#the-launcher-table): only in the built-in launcher

## Your first extension

Save this as `hello.lua`. It opens a one-row band at the bottom of the window that names the member in front, marks it
when its screen has been quiet for a while, and binds F5 to show or hide the band.

```lua
-- hello.lua: a band at the bottom that names the member in front.
local band

-- The member in front: the focused one in a group's view, else the one session.
local function front()
  local name, kind = wisp.focused()
  if kind == "member" and name ~= "" then return wisp.status(name) end
  return wisp.status()
end

local function draw(c)
  c:fill(1, 1, c.rows, c.cols, "bar")
  local st = front()
  if not st then return end
  local col = c:text(1, 2, wisp.icon("prompt") .. " " .. st.member, "bar+bold")
  if st.idle then c:text(1, col + 1, "quiet", "bar+muted") end
end

local function show()
  band = wisp.band{edge = "bottom", size = 1}
  band:draw(draw)
end

wisp.action("hello.toggle", function()
  if band then
    band:close()
    band = nil
  else
    show()
  end
end, {desc = "show or hide the hello band", palette = "Hello: show or hide"})
wisp.bind("F5", "hello.toggle")

-- The view draws an extension's bands again after each of its callbacks,
-- so empty handlers are enough to follow focus moves and member changes.
for _, ev in ipairs({"focus", "idle", "active", "status"}) do
  wisp.on(ev, function() end)
end

show()
```

Check that it compiles, then attach to a session with it:

```sh
wisp script check hello.lua
wisp attach build --script hello.lua
```

F5 now hides and shows the band, and the menu's search finds "Hello: show or hide".

## Loading an extension

| How | What runs it |
| --- | --- |
| `wisp attach SESSION --script FILE` | This drawn view, scoped to that one session. `--script` is repeatable. |
| `wisp attach --group NAME --script FILE` | This drawn view of the group, next to the group's own extensions. |
| `--script FILE,MODULE.lua,...` | The same, for an extension made of several files: the first is the main chunk, the others are modules. |
| `wisp group new NAME --script FILE` | Every drawn view of the group. The file is read once and kept with the group. |
| `wisp group script NAME FILE...` | Replaces the group's extensions; views that show the group load them again. |
| `wisp script check FILE...` | Nothing: it compiles each FILE (or `FILE,MODULE.lua,...`) as the view would, without running it, and exits 1 when one fails. It needs no server. |

An extension is named after its first file without `.lua`, and each module after its own file. Names hold letters,
digits, `.`, `_`, and `-`, start with a letter or digit, are not all digits (those are session numbers), and are at
most 64 bytes; two modules of the same name fail.
Files are read relative to the working directory and may be at most 1 MiB each. A group's extension is always one
file: `group new --script` and `group script` refuse a `FILE,MODULE.lua` list.

In a group's view, an extension given with `--script` replaces a group's extension of the same name for that view, and
a group's or `--script` extension named `layout` or `rail` replaces the built-in one (see
[The built-in extensions](#the-built-in-extensions)).

`print(...)` and `warn(...)` write to the host program's log. The `wisp` command discards that log while the view owns
the terminal, so during development draw what you want to see into a band or layer.

## How an extension runs

When the view starts an extension, it runs the main chunk once. The main chunk sets things up: it opens bands and
layers, registers actions and handlers, and starts timers. After that, the extension runs only in callbacks: an event
handler, a timer, an action, a draw function, or a layer's `on_close`. Callbacks run one at a time, each in its own
coroutine.

Calls that wait for the server, such as `wisp.input` or `wisp.call`, suspend the callback's coroutine and resume it when
the answer arrives. Other callbacks run in between, and the time spent waiting does not count against the time budget.
Inside a nested coroutine or a draw function, the same calls block instead, and the wait counts. One extension can wait
for at most 32 answers at once; a 33rd call returns the failure `limit`.

After every callback the view draws the extension's bands and layers again. There is no explicit redraw call: change
your data in a handler and the next picture shows it.

Calls report problems in two ways:

- A wrong argument (a missing string, an unknown option, a bad edge name) raises a Lua error, which `pcall` catches.
- A refusal or a failed request returns `nil, code, message`, so `local ok, code, msg = wisp.stop("web")` tells you
  why. Calls that succeed without a useful result return `true`.

| Code | Meaning |
| --- | --- |
| `refused` | The view does not hold the group's keyboard, the group's policy forbids the call, a box has the keys, or the view refused for another reason given in the message. |
| `no_session` | The name is not a member. |
| `unsupported` | The extension has no service, no drawn view, or no group topics for this call. |
| `running` | `wisp.start` on a member that runs. |
| `limit` | Too many waiting calls at once. |
| `too_large` | Topic data is larger than 256 KiB as JSON. |
| `bad_request` | `wisp.suggest` got a suggestion without text. |
| `timeout` | No answer in time. |
| `failed` | Any other failure. |

Failures from the server keep the server's code, such as `forbidden` (see [api.md section 2](api.md#2-errors)).

An error in a callback is logged and only that callback ends. An error in the main chunk stops the extension. A
callback that breaks a budget is aborted; three aborts within 10 seconds disable the extension for good, which closes
its bands and layers and stops its timers.

## The sandbox

Extensions get these parts of the standard library:

- `base`, without `dofile`, `loadfile`, and `collectgarbage`. `load` takes only a chunk given as a string, in text
  mode (`"t"`); binary chunks fail. `print` and `warn` go to the log.
- `string` without `string.dump`, and `table`, `math`, `utf8`, and `coroutine`.
- `os` with only `os.clock()` (seconds since the extension started, as a float) and `os.time()` (the current Unix
  time; it takes no arguments).
- `require(name)`, which loads only the extension's own modules (see [`wisp.require`](#utilities)).

There is no `io`, `package`, or `debug`, and no way to read files, start programs, or open connections.

Each callback has these budgets. The view's host program may change them; these are the defaults.

| Budget | Default | What happens |
| --- | --- | --- |
| Wall time | 50 ms per callback | Waiting for the server in the callback's own coroutine does not count. |
| VM steps | 50 million per callback | Also bounds Lua patterns. |
| Memory | 32 MiB allocated per callback | |
| Retained memory | 32 MiB kept between callbacks | Exceeding it disables the extension at once. |
| Stuck | 500 ms | A callback stuck where the budgets cannot reach (in a call that blocks) gets the extension abandoned at once. |
| Violations | 3 within 10 s | Disable the extension. |

`pcall` and `xpcall` cannot catch a budget abort: it unwinds to the callback.

Two rules differ from standard Lua:

- `setmetatable` installs a sealed copy of the metatable, without `__close` and `__gc`. `getmetatable` still returns
  the original table you passed. `__index`, `__newindex`, and `__call` added to the original later still work; other
  metamethods added later do not.
- At most 64 coroutines stay alive at once. Suspended coroutines that nothing refers to any more are closed between
  callbacks.

Other limits per extension:

| Limit | Value |
| --- | --- |
| Event handlers | 256 |
| Timers | 256 |
| Actions | 512, ids of 1 to 128 bytes, descriptions up to 256 bytes |
| Window key bindings | 512 |
| Bands and layers open at once | 64 |
| Clickable spans in one draw | 4096 |
| Waiting calls at once | 32 |
| `wisp.state` as JSON | 64 KiB |
| Any value encoded as JSON | 1 MiB |

Tables become JSON when they go to the server (input steps, conditions, topic data, `wisp.state`). A table whose keys
are exactly `1..n` becomes an array, any other table an object with string keys, and an empty table an object unless
[`wisp.array`](#utilities) marked it. Functions, coroutines, cycles, NaN, and infinities have no JSON form and fail.
JSON coming back turns into tables, with `null` as `nil` and whole numbers as integers.

## The keyboard and the policy

Several views can show the same group at once. Only the one that holds the group's keyboard may act; the others only
draw. `wisp.keyboard` says whether this view may act, and the `keyboard` event fires when that changes. In a single
session's view, `wisp.keyboard` is always true.

Calls that act need the keyboard: `wisp.input`, `wisp.pass_key`, `wisp.start`, `wisp.respawn`, `wisp.stop`,
`wisp.remove`, `wisp.ack`, `wisp.pause`, `wisp.reduce`, `wisp.emit`, and `wisp.call`. Without it they return
`nil, "refused", ...`. Reading calls (`wisp.status`, `wisp.screen`, `wisp.scrollback`, `wisp.wait`) and
`wisp.suggest` do not need it.

A group's policy limits what its extensions may do. It is set with `wisp group new --allow KEY=VALUE`, can only be
lowered afterwards (`wisp group reduce`, or [`wisp.reduce`](#acting-on-members)), and is readable as
[`wisp.allow`](#fields-of-the-wisp-table). Values are listed lowest first.

| Key | Values | Default | What it gates |
| --- | --- | --- | --- |
| `start` | `none`, `listed` | `listed` | `wisp.start` and `wisp.respawn`; `none` refuses both. |
| `read` | `none`, `screen` | `screen` | `wisp.screen`, `wisp.scrollback`, and `wisp.wait`; `none` refuses the first two and any wait that asks for the screen, matches its text, or names the foreground program, keeps the screen, command record, and alert hits out of other wait results, and leaves what the program reports about itself out of status tables and member events: the notification text, the window title (`title`, `terminal.title`), the working directory (`terminal.dir`), the foreground program (`process.foreground`), and the shell's last line. Names, `meta`, and how the member was started (`process.argv`, `process.dir`) stay. |
| `type` | `none`, `prompt`, `keys`, `free` | `free` | `wisp.input` and `wisp.pass_key`. `none` refuses both. `prompt` lets `wisp.input` paste one line at a shell prompt only, and refuses `wisp.pass_key`. `keys` lets input through only while no other input came in between and the terminal is not reading hidden input. |
| `manage` | `none`, `remove` | `remove` | `wisp.stop` and `wisp.remove`; `none` refuses both. |
| `clipboard` | `strip`, `allow` | `strip` | No call: whether the members' clipboard writes reach the view. `--clipboard` or `--allow clipboard=on` sets `allow`. |

Every call that reads or acts on a session is also authorized for the extension's identity. In the `wisp` command's
drawn view an extension reaches what the person attached reaches; a host program may pass its own authorizer. The
action each call asks for:

| Action | Calls |
| --- | --- |
| `status` | seeing the members at all (`wisp.members`, `wisp.status`, member events) |
| `read` | `wisp.screen`, `wisp.scrollback`, `wisp.wait` |
| `input` | `wisp.input`, `wisp.pass_key` |
| `respawn` | `wisp.start`, `wisp.respawn` |
| `stop`, `remove` | `wisp.stop`, `wisp.remove` |
| `ack` | `wisp.ack`, `wisp.pause` |
| `suggest` | `wisp.suggest` |
| `control` | `wisp.reduce` |
| `topic` | `wisp.emit`, `wisp.call`, and receiving pushes and calls |

## Fields of the wisp table

| Field | Type | Meaning |
| --- | --- | --- |
| `wisp.api` | integer | The API version, `1`. It rises only for changes that break extensions. |
| `wisp.group` | string or nil | The group's name in a group's view; `nil` in a single session's view. |
| `wisp.state` | table | Data the extension keeps between callbacks and, for a group's extension, between views (below). |
| `wisp.keyboard` | boolean | Whether this view may act (see above). Computed on every read. |
| `wisp.allow` | table | The group's policy: `start`, `read`, `type`, `manage`, and `clipboard`, each a string, defaults filled in. Computed on every read. |

`wisp.state` is a table you fill with plain data. After each callback that changed it, wisp saves it as JSON (at most
64 KiB; a larger or unencodable state is not saved, and the log says so). Where it is kept depends on the extension:

- An extension the group declares (`group new --script`, `group script`) keeps its state on the server as a retained
  push of the group topic `wisp.state/NAME`. Only the view holding the keyboard writes it, and the next view that shows
  the group starts with it.
- A host program may give the view a store of its own.
- Otherwise the state lives in memory and ends with the view.

When a newer state arrives from another view, wisp updates the same table in place, so references to `wisp.state`
stay valid.

```lua
wisp.state.opened = (wisp.state.opened or 0) + 1
if wisp.allow.type == "none" then
  print("this group's extensions may not type")
end
if wisp.group then print("showing group " .. wisp.group) end
```

## Utilities

`wisp.has(feature)` returns whether the extension API offers a feature: `"scripts"`, `"wait"`, `"topics"`, or
`"assistant"`. It describes this API, not the server's features that `group new --requires` checks.

`wisp.now()` returns the milliseconds since the extension started, as an integer.

`wisp.width(text)` returns the display width of text in terminal cells, with the view's rules (wide characters and
emoji take two cells, combining marks none).

`wisp.truncate(text, max_cols [, ellipsis])` returns text cut at a character boundary so it fits in `max_cols` cells,
with `ellipsis` (default `"…"`) where it was cut. Text that fits comes back unchanged; when not even the ellipsis fits,
it returns `""`.

`wisp.icon(name)` returns a one-cell symbol in the glyphs the person's terminal shows, or `""` for an unknown name. See
[Icons](#icons).

`wisp.match(pattern, text [, init [, {icase = true}]])` matches a regular expression in RE2 syntax, which runs in
linear time, unlike Lua patterns. `init` is the 1-based byte to start at (negative counts from the end). It returns the
start and end byte of the match followed by its captures (`nil` for a capture that did not take part), or `nil` when
nothing matches. A pattern longer than 4096 bytes or with a syntax error raises an error.

`wisp.array([t])` marks a table (a new one without an argument) to encode as a JSON array even when empty, and returns
it. A table that has another metatable raises an error.

`wisp.require(name)` is the same as `require(name)`: it runs one of the extension's modules once and returns what it
returned (`true` when it returned nothing). The name may end in `.lua`. A module that is not part of the extension, or
one that requires itself, raises an error.

```lua
local util = require("util")            -- util.lua, given as FILE,util.lua
local s, e, code = wisp.match([[exit (\d+)]], "make: exit 2")   -- 7, 12, "2"
local title = wisp.truncate("a very long title", 10)            -- "a very lo…"
local keys = wisp.array()                                       -- encodes as []
if wisp.has("topics") then print(wisp.now(), wisp.width("日本")) end   -- …, 4
```

## Events and timers

`wisp.on(event, fn)` registers a handler and returns a function that removes it. For `push` and `call`,
`wisp.on(event, topic, fn)` limits the handler to one topic. An unknown event name raises an error.

| Event | Arguments | Fires when |
| --- | --- | --- |
| `added` | status, name | A member's session appears. |
| `removed` | status, name | A member's session is removed. |
| `ended` | status, name | A member's program ends. |
| `status` | status, name | Anything else about a member changes. |
| `box` | status, name | The boxes over a member change (a `status` event fires too). |
| `idle` | status, name | A member's screen text has not changed for 5 seconds. |
| `active` | status, name | The screen text of an idle member changes again. |
| `keyboard` | on | This view gains (`true`) or loses (`false`) the group's keyboard. |
| `allow` | allow | The group's policy changes; the argument is the new `wisp.allow`. |
| `controller` | count | The number of controllers connected to the group's topics changes. |
| `focus` | none | What has the view's keyboard changes: another member, a layer, or a box. Read it with `wisp.focused()`. |
| `area` | none | The part of the window left for sessions changes: a resize, or a band opened or closed. Read it with `wisp.area()`. |
| `push` | data, topic | A controller pushes new retained data on a topic (see [Topics](#topics)). |
| `call` | data, topic | A controller calls this view on a topic; the handler answers (see [Topics](#topics)). |

The status argument is the table [`wisp.status`](#members) returns. `focus` and `area` events that come faster than the
handlers run are merged into one.

`wisp.after(ms, fn)` runs `fn` once after `ms` milliseconds, and `wisp.every(ms, fn)` runs it every `ms` milliseconds.
Both return a function that cancels the timer. Intervals below 16 ms are raised to 16 ms.

```lua
local stop_watching = wisp.on("ended", function(st, name)
  print(name .. " ended with " .. tostring(st.process and st.process.exit and st.process.exit.code))
end)

wisp.on("keyboard", function(on) print(on and "acting" or "watching") end)

local cancel = wisp.every(1000, function() end)   -- redraw once a second
wisp.after(10000, function()
  cancel()
  stop_watching()
end)
```

## Actions and keys

`wisp.action(id, fn [, {desc = "...", palette = "..."}])` registers an action, the unit that keys, clicks, and the
command palette run. Registering an id again replaces its function. `desc` describes it for `wisp.actions()`. A
`palette` label (one line, at most 64 characters) also offers the action in the view's command palette: the menu's
search lists it, and choosing it runs the action.

`wisp.actions()` returns every action in the order they were first registered, each as
`{id = ..., desc = ..., palette = ..., keys = {...}}`, where `keys` lists the window keys bound to it.

`wisp.bind(key, id)` binds a key for the whole window to an action; `wisp.bind(key, nil)` removes the binding. Window
keys are function keys and chords with Ctrl or Alt, so plain typing always reaches the sessions; other keys raise an
error. The drawn view recognizes Alt chords sent with the Esc prefix, in the kitty keyboard protocol, with xterm's
modifier parameter (such as Alt-Up), and with modifyOtherKeys; Alt with Shift and a letter is `"M-W"`, and with Shift
and another key the character Shift makes (`"M-!"`) where the terminal reports it. An Esc typed right before a key
can arrive as that key with Alt. A window key that an extension's action takes does not reach the session; unbound
keys do. Keys for a layer are bound with [`layer:bind`](#bands-and-layers).

Keys are written in the view's names (`"F5"`, `"Ctrl-U"`, `"^U"`, `"<C-u>"`, `"PgUp"`, `"S-Tab"`, `"Esc"`) or in the
names input steps take (`"C-u"`, `"pageup"`, `"escape"`, `"M-x"`); both name the same binding. Key names are at most
64 bytes.

An action's function gets one table, the event, that says what ran it:

| `ev.source` | Other fields |
| --- | --- |
| `"key"` | `id`, and `key`, the key as the view reported it; or, for a paste that a `"*"` binding took, `text` instead of `key`. |
| `"click"` | `id`, `row` and `col` of the click within the band or layer, and `arg`, the value given to `canvas:text`. |
| `"palette"` | `id`, and `arg` when the palette passed one (see [`launcher.choose`](#the-launcher-table)). |

```lua
wisp.action("notes.toggle", function(ev)
  print("ran by " .. ev.source)
end, {desc = "show or hide the notes", palette = "Notes: show or hide"})
wisp.bind("Ctrl-N", "notes.toggle")
wisp.bind("F6", "notes.toggle")

for _, a in ipairs(wisp.actions()) do
  print(a.id, a.palette or "", table.concat(a.keys, " "))   -- notes.toggle  Notes: …  Ctrl-N F6
end
```

## Members

A member is a session the extension sees: in a group's view, the group's sessions, named by their member name (or their
session name or ID when they have none); in a single session's view, that one session.

`wisp.members()` returns the members' names: first the members the group lists, in its order (also those without a
session yet), then the other sessions by number.

`wisp.status([name])` returns a member's status table, or `nil` for an unknown name. It answers at once from what the
extension already knows, also inside a draw function. Without a name it describes the member the view showed first (in
a single session's view, the session); use `wisp.focused()` for the member in front now. With several sessions of one
member it picks the running one, else the newest.

The status table is the session object of [api.md section 5](api.md#5-the-session-object) (`id`, `number`, `name`,
`group`, `meta`, `process`, `terminal`, `activity`, `shell`, `clients`, `over`, and the others), plus these fields:

| Field | Meaning |
| --- | --- |
| `member` | The member's name. |
| `state` | `pending`, `running`, `ended`, or `lost` (from `process.state`). |
| `cols`, `rows` | The terminal's size. |
| `title` | The terminal's title, when it has one and the policy lets the extension read screens. |
| `hidden_input` | Whether the terminal reads input without echo (a password prompt), where the platform can tell. |
| `idle` | Whether the screen text has not changed for 5 seconds. |
| `assistant` | The assistant part of the attention section: `paused`, `suggestion` (`text`, `note`, `by`, `at`), and the others of [api.md section 6.8](api.md#68-assistants). |
| `attention` | A word when something needs the person: the attention flag's text, `"alert"`, `"notification"`, or `"bell"`. Otherwise the attention section as a table, or `nil`. Check `type(st.attention) == "string"`. |

`wisp.boxes([name])` returns the boxes over one member, or over every member, as a list of `{id = ..., member = ...}`.
A box is a session shown over another one, such as a password prompt that pops up.

```lua
for _, name in ipairs(wisp.members()) do
  local st = wisp.status(name)
  if st and st.state == "running" and type(st.attention) == "string" then
    print(name .. " needs you: " .. st.attention)
  end
end
print(#wisp.boxes() .. " boxes open")
```

## Acting on members

These calls wait for the server, so they suspend the callback (see [How an extension runs](#how-an-extension-runs)).
Each returns its result, or `nil, code, message`.

`wisp.screen(name [, view])` returns a member's screen as text. `view` is a ViewSpec table from
[api.md section 6.1](api.md#61-views-and-screens): `format` (`"plain"`, `"vt"`, `"html"`, or `"grid"`), `unwrap`,
`tail`, `region`, `since`, `after_input`, `max_bytes`. With `format = "grid"` it returns the whole screen table instead
of text. `wisp.scrollback(name [, view])` is the same with the history above the screen included. Both need the policy
`read = screen`.

`wisp.input([name,] step)` types one input step into a member, by default the one the view showed first. The step is
one entry of an input batch from [api.md section 6.3](api.md#63-input-batches): `{text = "ls"}`, `{paste = "..."}`,
`{keys = {"C-c", "enter"}}`, `{mouse = {...}}`, `{focus = "in"}`, or `{sleep_ms = 50}`, optionally with
`secret = true`. It returns the batch's `input_seq`. It needs the keyboard and follows the policy's `type` value.

`wisp.wait(name, until)` waits for a condition and returns the wait result. `until` is the Until body of
[api.md section 6.2](api.md#62-waits-and-conditions): `{any = {...}, timeout_ms = ..., view = ...}`. Running out of
time is the outcome `timeout`, not a failure. Under the policy `read = none` a wait that asks for a `view` or has a
`text`, `regex`, `typed`, or `foreground` condition (also inside `all`) fails with `refused`, like `wisp.screen`; other waits
return only the outcome, `met`, `seq`, `input_seq`, `missed`, and `lost`, without `screen`, `command`, or `hits`.

`wisp.start(name)` starts a member the group lists that has no session and returns the new session's ID. For a member
whose program ended it runs the program again, as `wisp.respawn` does, and returns `true`; for one that runs it fails
with `running`. `wisp.respawn(name)` runs an ended member's program again in the same session. Both need the policy
`start = listed`.

`wisp.stop(name)` stops a member's program. `wisp.remove(name [, {force = true}])` removes a member's session; `force`
stops it first (without it, removing a running session fails with `running`). Both need the policy `manage = remove`.

`wisp.ack(name [, shown])` acknowledges what the person saw of a member, which clears its attention. `shown` holds the
counters the view showed (`seq`, `bells` or `bell_count`, `notifications` or `notification_count`, `hit` or `hit_seq`);
without it, everything is acknowledged.

`wisp.suggest(name, suggestion)` proposes input for a member: `{text = ..., note = ..., by = ...}`. The text is at most
16 KiB without control characters other than tabs, so it can never press Enter. A proposal never types: a person
accepts it, for example with the built-in assistant's F9. `wisp.suggest(name, nil)` withdraws the open proposal. Pass
`nil` as the name for the member the view showed first. It needs no keyboard.

`wisp.pause(name, paused)` pauses (`true`) or resumes (`false`) a member's assistants. Pass `nil` as the name for the
member the view showed first.

`wisp.reduce{start = ..., read = ..., type = ..., manage = ..., clipboard = ...}` lowers the group's policy. A value
that would raise one refuses the whole call and changes nothing; `clipboard = false` or `"off"` means `"strip"`. It
needs the keyboard and the `control` action on the group, and fires the `allow` event when it succeeds.

```lua
wisp.action("deploy", function()
  local seq, code, msg = wisp.input("shell", {text = "make deploy\r"})
  if not seq then return print("cannot type: " .. code .. ": " .. msg) end
  local res = wisp.wait("shell", {
    any = {{text = "deployed"}, {regex = "error|failed", icase = true, fail = true}},
    timeout_ms = 60000,
  })
  if res and res.outcome == "met" then
    print(wisp.screen("shell", {tail = 3}))
  else
    wisp.suggest("shell", {text = "make rollback", note = "the deploy failed", by = "deploy.lua"})
  end
end, {palette = "Deploy"})

wisp.action("lock-down", function()
  wisp.reduce{type = "none", manage = "none"}
end)
```

## Topics

A group's topics connect its displays (the views, with their extensions) to controllers: other programs or `wisp group
push` and `wisp group call`. A controller pushes retained data that every display receives, calls the display holding
the keyboard and waits for its answer, and watches what displays emit. A topic name is 1 to 128 bytes without control
characters; data is any JSON value up to 256 KiB. Extensions outside a group, and the built-in layout and rail, are not
connected to topics.

`wisp.pushed([topic])` returns the latest retained push of a topic, or without a topic a table of all of them by topic.

`wisp.emit(topic, data)` sends an event to the group's controllers and observers, and returns `true`.

`wisp.call(topic, data [, timeout_ms])` asks the group's controllers and returns the first answer (`true` when the
answer is `null`). The timeout defaults to 10 seconds and may be 1 to 600000 ms.

A `push` handler gets the data and the topic. A `call` handler answers a controller's call: of the handlers registered
for that topic or for all topics, the one registered first runs, and its first return value is the answer. To refuse, return
`nil, "refused", message` or `nil, "failed", message`. A view without the keyboard refuses calls without running the
handler.

```lua
wisp.on("push", "deploy/status", function(data, topic)
  wisp.state.deploy = data          -- the band shows it on the next draw
end)

wisp.on("call", "ui/members", function(data)
  return wisp.members()
end)

wisp.action("ask", function()
  local answer, code = wisp.call("ops/ready", {member = "web"}, 5000)
  wisp.emit("ui/asked", {ready = answer, code = code})
end)
```

From a shell: `wisp group push ops deploy/status '{"phase":"done"}'` and `wisp group call ops ui/members`.

## Drawing

### The window and the area

`wisp.window()` returns the whole terminal window's `cols, rows`. `wisp.area()` returns the part left for sessions
after the bar and the bands, as `{col = ..., row = ..., cols = ..., rows = ...}`, counted from 1. Without a drawn view
both return zeros.

### Bands and layers

`wisp.band{edge = ..., size = ...}` reserves rows or columns at an edge of the window and returns the band. `edge` is
`"top"`, `"bottom"`, `"left"`, or `"right"`; `size` is 1 to 1000 rows (top, bottom) or columns (left, right), default
1. Bands take their room in the order they were opened, each from what the earlier ones left.

`wisp.layer{...}` opens a layer over the sessions (below boxes) and returns it. All options are optional:

| Option | Meaning |
| --- | --- |
| `z` | The stacking order among layers, 0 to 999; higher is on top. |
| `modal` | A modal layer takes the keyboard when it opens, and may bind `"*"`. |
| `anchor` | `"center"`, `"top"`, `"bottom"`, `"left"`, `"right"`, `"top-left"`, `"top-right"`, `"bottom-left"`, or `"bottom-right"`. `"top"` sits at the top edge, centered across. Without an anchor, `col` and `row` place the layer. |
| `col`, `row` | Where the layer starts in the area, counted from 1; default 1. |
| `cols`, `rows` | The layer's size; default the whole area. |
| `on_close` | A function run when the layer closes, with the layer as its argument. |

Positions and sizes are a cell count (0 to 10000) or a share of the area such as `"50%"`.

Bands and layers share these methods:

| Method | What it does |
| --- | --- |
| `s:draw(fn)` | Sets the draw function, `fn(canvas)`. The view calls it whenever it needs the surface's picture. |
| `s:close()` | Closes the band or layer; a layer's `on_close` runs after the current callback. |
| `s:is_open()` | Returns whether it is still open. |

Layers also have these; on a band they raise an error:

| Method | What it does |
| --- | --- |
| `l:bind(key, id)` | Binds a key to an action while the layer has the keyboard; `l:bind(key, nil)` removes it. Any key may be bound. `"*"` (modal layers only) takes every key and paste that no other binding of the layer takes. |
| `l:move{...}` | Places the layer again with the position options of `wisp.layer` (`anchor`, `col`, `row`, `cols`, `rows`); `z` and `modal` stay. Returns `true`. |
| `l:on_close(fn)` | Sets or, with `nil`, clears the function run when the layer closes. |

While a layer has the keyboard, every key goes to its bindings, and keys it does not bind are dropped rather than
passed to a session. The detach key, and `c` in the menu, close the topmost modal layer; its `on_close` runs.

```lua
local help = wisp.layer{anchor = "center", cols = 40, rows = 6, z = 5, modal = true,
  on_close = function() print("help closed") end}
help:draw(function(c)
  c:fill(1, 1, c.rows, c.cols, "panel")
  c:box(1, 1, c.rows, c.cols, "panel+panel_edge")
  c:text(2, 3, "Press q to close", "panel+bold")
end)
wisp.action("help.close", function() help:close() end)
help:bind("q", "help.close")
help:bind("*", "help.close")        -- any other key closes it too
```

### Canvases

A draw function gets a canvas, which works only while that draw call runs. Rows and columns count from 1, and drawing
outside the canvas is clipped.

| Name | What it does |
| --- | --- |
| `c.cols`, `c.rows` | The canvas size in cells. |
| `c:text(row, col, text [, tone [, action [, arg]]])` | Writes text in a tone (default `"plain"`) and returns the column after it. With an action id the text is clickable: a click runs the action with `ev.source = "click"` and `ev.arg = arg`. |
| `c:fill(row, col, rows, cols [, tone [, ch]])` | Fills a rectangle with a character (default a space). |
| `c:box(row, col, rows, cols [, tone [, kind]])` | Draws a frame along the rectangle's edges, leaving its inside alone. `kind` is `"rounded"` (default), `"heavy"`, or `"dashed"`; the view draws ASCII frames where the person's terminal wants that. |
| `c:width(text)` | The display width of text in cells. |

```lua
band:draw(function(c)
  c:fill(1, 1, c.rows, c.cols, "surface_alt")
  local col = 2
  for _, name in ipairs(wisp.members()) do
    col = c:text(1, col, " " .. name .. " ", "key", "pick", name) + 1
  end
end)
wisp.action("pick", function(ev) wisp.focus(ev.arg) end)
```

### Tones and theme tokens

A tone is words joined with `+`, such as `"panel+accent+bold"`. Scripts never name colors: the view's theme colors each
role for the person's terminal (`[attach] theme` picks auto, dark, light, or mono), and words it does not know are ignored.

| Words | Kind | Meaning |
| --- | --- | --- |
| `plain` | attribute | Nothing; the default. |
| `dim`, `bold`, `underline`, `inverse` | attribute | Text attributes. |
| `accent` | foreground | What has the person's focus. |
| `ok`, `error`, `attention` | foreground | Success, failure, something that waits for the person. |
| `muted`, `border` | foreground | Secondary text; quiet lines and frames. |
| `panel_edge` | foreground | A focused panel's frame. |
| `surface` | background | The terminal's own background. |
| `surface_alt` | background | A background a little off the surface, for headers and alternate rows. |
| `selection` | background | The selected row. |
| `bar` | background | The bar and the menu strip. |
| `key` | background | A key cap: something the person can press. |
| `panel` | background | Boxes, cards, and other panels. |
| `pill_ok`, `pill_warn`, `pill_err` | background | Small badges that say all is well, something waits, something failed. |
| `glow` | background | A faint accent background behind what has the focus. |
| `shadow` | background | A panel's one-cell shadow; nothing below 256 colors. |
| `state`, `state_bold` | foreground | Meant for box frames: the color of the box's state (accent while the box has the keys, attention while it waits, muted while it sleeps); `state_bold` adds bold. Outside a box frame it is the accent. |

Words apply from left to right. A background word also sets the text color that reads on it, so put a foreground word
after it: `"panel+accent"`, not `"accent+panel"`.

### Icons

`wisp.icon(name)` returns one of these symbols, one cell wide, in the glyphs the person chose with `[attach] glyphs`:
a Nerd Font icon with `nerd`, else the Unicode symbol, else ASCII with `ascii`. An unknown name returns `""`.

| Name | Unicode | ASCII | | Name | Unicode | ASCII |
| --- | --- | --- | --- | --- | --- | --- |
| `ok` | ✓ | `+` | | `group` | ▸ | `>` |
| `fail` | ✗ | `x` | | `host` | @ | `@` |
| `warn` | ▲ | `!` | | `masked` | • | `*` |
| `attention` | ! | `!` | | `wait` | … | `~` |
| `prompt` | ❯ | `>` | | `menu` | ≡ | `=` |
| `agent` | ◆ | `*` | | `note` | ¶ | `#` |
| `rec` | ● | `*` | | `edge` | ▌ | `\|` |
| `dot` | • | `*` | | `sep` | ▏ | `\|` |

### Box frames

`wisp.box_frame(fn)` makes the extension draw the frames of boxes, the sessions that pop up over another one;
`wisp.box_frame(nil)` gives that back to the view. When no extension draws them, the built-in box extension does. The
view paints the box's program and its shadow; `fn(canvas, box)` draws the frame on a canvas the size of the whole frame.
The `box` table:

| Field | Meaning |
| --- | --- |
| `title` | The box's title. |
| `grab` | When the box takes the keys: `"pause"` (when the person pauses typing), `"now"`, or `"never"`. |
| `phase` | `"arrived"`, `"opening"`, `"settle"`, `"keys"`, `"asleep"`, or `"aside"`. |
| `state` | A word for the person, such as `"keys here"`, `"wait…"`, or `"asleep: any key wakes"`; absent for a box that never takes the keys. |
| `behind` | For a box over a frozen picture, such as `"behind: 14:05, still runs"`. |
| `hint`, `short_hint` | The keys that set the box aside, such as `"Esc or Ctrl-q later"` and `"Esc/Ctrl-q later"`. |
| `aside_keys` | A list of every key that sets the box aside now, as people read them (`{"Esc", "Ctrl-q"}`): the detach key while the box is open, and Esc too while the box has the keys, unless the view passes Esc on. |
| `count` | Which box of several this is, such as `"2 of 3"`. |
| `cols`, `rows` | The size inside the frame. |

Absent fields are `nil`. The `state` and `state_bold` tones follow the box's state.

```lua
wisp.box_frame(function(c, box)
  local aside = box.phase == "aside"
  c:box(1, 1, c.rows, c.cols, aside and "muted" or "state", aside and "dashed" or "rounded")
  c:text(1, 3, " " .. box.title .. " ", "bold")
  if box.state then
    local word = " " .. box.state .. " "
    c:text(c.rows, 3, word, box.state:find("wait", 1, true) and "pill_warn" or "state_bold")
  end
  if box.aside_keys then
    local hint = table.concat(box.aside_keys, "/") .. " later"
    c:text(c.rows, c.cols - c:width(hint) - 1, hint, "muted")
  end
end)
```

## Placing and focusing members

In a group's view, the member in front fills the area by default. Once an extension places members, the view shows the
placed ones instead.

`wisp.place(name, rect [, opts])` shows a member in a rectangle of the area and returns `true`. `rect` is
`{col = ..., row = ..., cols = ..., rows = ...}`, each a cell count or a share such as `"50%"`; `col` and `row` count
from 1 within the area, missing values mean 1 for `col` and `row` and the whole area for `cols` and `rows`, and the
rectangle is cut to the area. Options:

| Option | Meaning |
| --- | --- |
| `resize` | `"auto"` (the default) resizes the member's terminal to the rectangle; `"keep"` leaves its size alone. |
| `frame` | `true` draws a frame inside the rectangle, titled with the member's name and in the accent while it has the keyboard; the terminal takes the inside. A click on a framed member gives it the keyboard. |
| `rows` | `"last:N"` (1 to 1000) shows only the member's last N rows (fewer when the rectangle is lower), ending with the last row that holds text or the cursor, at the top of the rectangle. Such a member keeps its size, as with `resize = "keep"`, takes no clicks, and `wisp.focus` refuses it with `refused`; a member already in front keeps the keyboard, and the view's own menu and overview can still bring it to the front. With `frame = true` the frame fits the rows shown. |

`wisp.unplace(name)` hides a placed member again.

`wisp.focus(target)` moves the view's keyboard to a member (by name) or to one of the extension's layers, through the
view's focus gate, and returns `true`. A closed layer fails with `refused`.

`wisp.focused()` returns what has the view's keyboard as two values: the member's name and `"member"`; the layer and
`"layer"` (the layer is `nil` when it belongs to another extension); `nil` and `"box"` while a box has the keys; or
`nil, nil` without a drawn view. In a single session's view the member's name is `""`; call `wisp.status()` without a
name there.

`wisp.pass_key(key)` types a key into the member that has the keyboard, never into a box. It works like any input: it
needs the keyboard, a `type` policy of `keys` or `free`, and the `input` action. It fails with `refused` when no member
has the keyboard.

While a box has the keys, the view refuses `wisp.place`, `wisp.unplace`, `wisp.focus`, `wisp.pass_key`, and opening a
modal layer, with the message "a box has the keys".

```lua
-- Two members side by side, framed.
local a = wisp.area()
local half = a.cols // 2
wisp.place("api", {col = 1, row = 1, cols = half, rows = a.rows}, {frame = true})
wisp.place("web", {col = half + 1, row = 1, cols = a.cols - half, rows = a.rows}, {frame = true})

wisp.action("swap", function()
  local name, kind = wisp.focused()
  wisp.focus(kind == "member" and name == "api" and "web" or "api")
end)
wisp.bind("Ctrl-O", "swap")
wisp.bind("F2", "send-enter")
wisp.action("send-enter", function() wisp.pass_key("Enter") end)
```

## The built-in extensions

The drawn view ships a few extensions written with this same API. Their sources are in `ext/lua/builtin/` and make good
examples.

- **layout** (`layout.lua`, group views): its actions `layout_vertical`, `layout_horizontal`, `layout_tiles`, and
  `layout_zoom` place the running members side by side, stacked, as tiles, each framed, or show the member with the
  keyboard alone (the start). The menu keys `|`, `-`, `t`, and `z` run them; the palette lists those menu entries
  (such as "side by side") rather than the actions' own labels. It places members again when they come and go and when the area changes.
- **rail** (`rail.lua`, group views): its action `rail_toggle` shows or hides a band at the left that lists the members
  with their state, 18 columns wide, or 3 columns of icons in a window narrower than 100 columns. A click on a member
  gives it the keyboard. The menu key `g` runs it; it starts hidden.
- **box** (`box.lua`): draws box frames when no other extension calls `wisp.box_frame`.
- **assistant** (`assist.lua`, single session views only): shows an assistant's open suggestion with keys to accept
  (F9) or dismiss (F10) it, binds F12 to pause and resume the session's assistants, and shows a badge while they are
  paused. A group's view does not run it. The keys come from the config keys `[attach] assistant_accept`,
  `assistant_dismiss`, and `assistant_pause` (a function key, a `Ctrl-` chord, or `off`), which the view hands the
  extension as a module named `assistant_keys`, such as `return {accept = "F9", dismiss = "F10", pause = false}`.
- **launcher** (`launcher.lua`): the full-screen list that a bare `wisp` opens. It alone gets
  [the launcher table](#the-launcher-table).

The built-in layout and rail are not connected to the group's topics: they never hold the keyboard, bind no window
keys, and keep `wisp.state` in memory. They only draw, place, and focus.

To replace the layout or the rail, declare a group extension (or pass a `--script` extension) named `layout` or `rail`.
The view then runs yours instead of the built-in one, and the menu keys run your extension's actions of the same ids
(`layout_vertical`, `layout_horizontal`, `layout_tiles`, `layout_zoom`, and `rail_toggle`); a missing one shows a
notice. The palette lists the menu's entries for those keys, so a `palette` label on these actions does not show. Unlike the built-ins, a replacement is connected to the group's topics like any group extension.

```lua
-- layout.lua: a replacement that knows only zoom and "everyone stacked".
local placed = {}
local function stack()
  local list = {}
  for _, n in ipairs(wisp.members()) do
    local st = wisp.status(n)
    if st and st.state == "running" then list[#list + 1] = n end
  end
  local a = wisp.area()
  for i, n in ipairs(list) do
    local top = (i - 1) * a.rows // #list
    wisp.place(n, {col = 1, row = top + 1, cols = a.cols, rows = i * a.rows // #list - top}, {frame = true})
    placed[n] = true
  end
end
local function zoom()
  for n in pairs(placed) do wisp.unplace(n) end
  placed = {}
end
wisp.action("layout_horizontal", stack)
wisp.action("layout_zoom", zoom)
wisp.action("layout_vertical", stack)
wisp.action("layout_tiles", stack)
```

The overview that the menu's `Tab` opens is part of the drawn view itself, not an extension, so no extension replaces
it.

## The launcher table

The global table `launcher` exists only in the built-in launcher (`launcher.lua`); other extensions do not have it. It
lists every session and group, acts on them, and hands the terminal to attaches. In the launcher, `wisp.bind` takes any
key and `"*"`, a paste reaches the window's `"*"` binding, `wisp.place` and `wisp.unplace` also take a session number
(to preview it), a placement replaces the session placed before, an action named `daemon_event` runs, without an event
table, whenever any session changes, and each callback may run for 500 ms of wall time instead of 50 ms.

`launcher.info` is a table: `only` (the one session number the launcher shows, with `attach -r`), `last_detached` (the
number of the session this terminal last detached from), `no_keys`, `detach_key`, `max_name` (the longest name, 64),
and `nested` (the number of the session the launcher runs inside).

Calls that take a session take its number, as the last `launcher.sessions()` listed it; an unknown number fails with
`no_session`. Each call is authorized like the matching `wisp` call.

| Function | What it does |
| --- | --- |
| `launcher.sessions()` | Returns every visible session, newest first, and the list of `"#N"` references this terminal was attached to. |
| `launcher.groups()` | Returns every group: `name`, `name_w`, `implicit`, `attaches`, `specs`, `running`, and `sessions` (`id`, `member`, `state`). |
| `launcher.pick(sessions, groups, filter [, only])` | Returns the rows the list shows, most urgent first (`{key, s, member}` for a session, `{key, g}` for a group, members after their group), and the column widths and counts (`id`, `name`, `state`, `writer`, `running`, `need`, `failed`). |
| `launcher.filter(filter, text)` | Whether text matches the list's filter: a glob ignoring case when it has `*` or `?`, else a substring ignoring case. |
| `launcher.attach(n [, {force = true}])`, `launcher.attach(group, {group = true})` | Hands the terminal to an attach and returns `{kind, text}` once it is back: `detached`, `exited`, `taken`, `refused`, `switch_session`, or another word. |
| `launcher.new_shell()` | Starts a shell session and returns its number. |
| `launcher.start(id)` | Starts a start file entry in the background and returns its exit code. |
| `launcher.entries()` | Returns what the start file can start, as `{id, group}` entries, or `nil, message`. |
| `launcher.choose{title, items, action}` | Shows the view's palette over a list (below). |
| `launcher.ack(session)` | Acknowledges a session table as `launcher.sessions()` gave it. |
| `launcher.stop(n)`, `launcher.remove(n)` | Stop or remove a session. |
| `launcher.remove_many({n, ...})` | Removes sessions and returns how many went. |
| `launcher.rename(n, name)` | Renames a session; `""` clears its name. |
| `launcher.restart(n)` | Runs an ended session's program again and returns its number. |
| `launcher.copy(n)` | Copies a session's screen to the person's clipboard. |
| `launcher.history(n)` | Shows a session's history in a pager. |
| `launcher.record_path(n)` | Returns the file of the session's latest recording, or fails with `no_recording`. |
| `launcher.play(path)` | Plays a recording file in the terminal and returns its exit code. |
| `launcher.refusal(n)` | Why the view would not preview a session, or `nil`. |
| `launcher.quit([code])` | Ends the launcher with an exit code (0 to 255) once the current callback returns. |
| `launcher.clock()`, `launcher.window()`, `launcher.width(text)`, `launcher.icon(name)` | The same as `wisp.now`, `wisp.window`, `wisp.width`, and `wisp.icon`. |

A session table from `launcher.sessions()` has `id` (the number), `sid` (the ID), `name`, `label` (the name, else
`"box of #N"` or the program's name) with `label_auto`, `state`, `word` (the state as the list shows it), `tone`,
`rank`, `needs`, `age`, `command`, `cwd`, `title`, `transport`, `pid`, `ended`, `ended_by`, `group`, `member`, `meta`,
`env`, `host`, `prod`, `self`, `read_only`, `viewers`, `writer`, `cols`, `rows`, `history_rows`, `recording`,
`recording_segments`, `notification` (`title`, `text`), `unseen_notify`, `bell_count`, `notification_count`, `hit_seq`,
and `seq`, plus display widths `name_w`, `label_w`, `word_w`, and `writer_w`. Fields without a value are absent.

`launcher.choose{title = ..., items = {...}, action = ...}` shows the view's palette over up to 1000 items, each
`{id = ..., label = ..., hint = ...}` (the label defaults to the id; ids are at most 128 bytes). Choosing an item runs
the action with `ev.source = "palette"` and the item's id as `ev.arg`. It returns `true` at once, or `nil, message`.

```lua
wisp.action("start_entry", function(ev)
  local code = launcher.start(ev.arg)
  if code ~= 0 then print("start failed with " .. code) end
end)

wisp.action("start_menu", function()
  local items = {}
  for _, e in ipairs(launcher.entries() or {}) do
    items[#items + 1] = {id = e.id, label = e.group and ("group " .. e.id) or e.id}
  end
  local ok, err = launcher.choose{title = "start", items = items, action = "start_entry"}
  if not ok then print(err) end
end)
```
