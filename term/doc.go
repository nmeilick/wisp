// Package term is one session's terminal: a vt engine plus everything derived from the program's output.
//
// A Terminal takes the program's output (Write) and keeps, besides the engine's screen:
//
//   - the session's seq, which grows with every change of the screen, size, or derived state, the output offset,
//     and the times of the latest output, text change, visible change, and input;
//   - change tracking per row: each row remembers the seq at which its text and its look last changed, also after
//     it scrolled into the history (for a bounded number of history rows), so views and waits can ask what changed
//     after a seq;
//   - shell marks (OSC 133): the shell's state, prompt counts, and command records with their output;
//   - alerts, named persistent conditions whose hits are logged and reported;
//   - attention counters (bells, notifications), title, working directory, and modes.
//
// Views (Screen) render plain text, VT, HTML, or a cell grid, of the screen, its history, a region, the last lines,
// or the lines changed after a seq. Waits (Wait, Waiter.Check) evaluate api.Until conditions on every change and at
// deadlines. Snapshot and Restore carry the engine and the derived state across a holder's self-upgrade; Rebuild
// replays raw output into a fresh engine after an engine failure; Compact returns memory after content shrank.
//
// # Concurrency
//
// A Terminal is owned by one goroutine at a time; the session layer serializes every call. Events go to the
// Options.Sink and replies to the program's queries to Options.Reply, synchronously, at the end of the call that
// caused them; a sink may read the terminal but must not change it (no writes, resizes, resets, snapshots,
// rebuilds, setters, or Close).
//
// # What the session layer does
//
// The session layer feeds output with Write, writes replies from Options.Reply to the program, calls Input before
// each input batch it writes, reports PTY sampling with SetHiddenInput, SetTTY, and SetForeground, and the end
// with SetEnded. It runs Tick at Deadline and every pending Waiter's Check after each call and at the waiter's
// Deadline. Clipboard writes reach it as Clipboard events only when the policy allows them; removing OSC 52 from
// the raw output it forwards to attached clients is its job.
//
// # Program marks
//
// A program places a mark into the output timeline by printing ESC ] 7770 ; mark ; LABEL ST (ST is ESC \ or BEL;
// LABEL is at most 256 bytes of UTF-8 without control characters). The terminal reports it as a Marked event with
// source "program" and the output offset right after the sequence. Ghostty assigns no meaning to OSC 7770.
package term
