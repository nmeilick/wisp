// Package lua runs wisp extensions: Lua 5.4 programs that draw bars, menus, and layers around a group's sessions,
// react to the sessions' events, talk to the group's controllers over topics, and act on the sessions within the
// group's policy.
//
// Every extension runs in its own [Runtime]: a sandboxed Lua state (github.com/arnodel/golua) with the safe parts of
// the standard library (base without file access or binary chunks, string, table, math, utf8, coroutine, and a clock
// from os), modules only from the extension's own sources, and per-callback budgets for time, CPU, and memory that
// pcall cannot swallow. An extension that breaks its budgets repeatedly is disabled, and one whose callback is
// stuck for 500 ms where the budgets cannot reach (a blocking host call) is abandoned at once.
//
// Two deviations from standard Lua keep the budgets airtight: setmetatable installs a sealed copy of the metatable
// without __close and __gc (getmetatable still returns the original, and __index, __newindex, and __call added to
// the original later still work, but other metamethods added later do not), and at most 64 coroutines stay alive,
// with unreachable suspended ones closed between callbacks.
//
// wisp.state is kept by the manager as the retained push of the group topic api.StateTopicPrefix+NAME, written by
// the display holding the keyboard; Config.State overrides that with a host store.
//
// The extension API is the global table wisp, under no other name: wisp keeps no compatibility with the
// extensions of other programs. Calls that act on sessions go through a wisp.Service, and every one of them is first
// authorized as an api.Action for the extension's principal by the configured wisp.Authorizer.
//
// Drawing is described by the [UI] and [Canvas] interfaces, which a drawn view implements; without a UI an extension
// runs headless and its drawing calls report unsupported.
//
// All Lua code runs on the goroutine that called [Runtime.Run]. Calls that wait for a server suspend the callback's
// coroutine and resume it when the answer arrives, so other callbacks run in between and waiting does not count
// against the time budget.
package lua
