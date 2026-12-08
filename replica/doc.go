// Package replica mirrors a session's terminal inside the host process, so the host can read cells, screens, and
// modes, and evaluate waits, without a round trip to the session for every read.
//
// [Follow] opens an attach stream on any wisp.Session (by default in the preview role, so the replica neither counts
// as a viewer nor keeps an idle session alive) and runs a second terminal engine fed only by that stream: each reset
// frame starts a fresh engine of the reset's size and applies its redraw bytes, output frames are applied as they
// come, and resize, mode, and exit frames update the size, the line discipline, and the end. The engine's replies to
// terminal queries are discarded; the session's own engine already answered them. Engine snapshots are never used,
// because their format may differ between versions.
//
// # What the replica follows
//
//   - Overflow: when the replica reads too slowly, the session drops the queued output and sends a reset with resync
//     set; the replica rebuilds its picture from it. [Info.Resyncs] counts these.
//   - Dropped streams: when the stream fails or the server shuts down, the replica attaches again with growing pauses
//     for as long as the session exists, resuming at the output offset of the last output frame it applied. The
//     session replays the output and size changes from there, or starts with a reset when it no longer holds them.
//     When the server sent output frames without offsets, the replica asks for a fresh reset instead, since its
//     count of those bytes can lag behind the session's.
//   - Program ends and respawns: the replica attaches with AttachOptions.Respawn, so the stream outlives the program.
//     An exit frame marks the picture ended (waits end with outcome ended, [Info.Ended] is set), and a respawn frame,
//     or a ready frame that reports the program running again after a reconnect, marks it running again.
//   - The end: when the session is removed, following stops and the final picture stays readable until Close.
//     Following also stops, with [Replica.Err] set, when the stream is ended for a reason that attaching again would
//     not fix (detached, revoked, refused).
//
// # Reads and their limits
//
// Every read method is safe for concurrent use. Reads see the replica's picture, which lags the session by the
// stream's latency: a wait evaluated here can hold a little later than the same wait on the session, and a screen read
// here can miss output the session already shows. Use the session's own Wait when the answer must be authoritative,
// such as right after typing input.
//
// Seqs are the replica's own: they start at the seq of the first reset and grow with every change the replica sees,
// but they do not match the session's seqs and are only comparable with other seqs from the same replica (as Since in
// its views and waits). Offsets are the session's output offsets.
//
// Waits run on the replica's engine, which knows only what the attach stream carries. Conditions that need more are
// refused with code unsupported: after_input (the replica does not see input), alert (alerts are kept by the session),
// and foreground (the stream does not report the foreground process). Prompt and command_ended conditions see only the
// shell marks that arrived after the replica's latest reset. When the picture is rebuilt during a wait (a resync, or
// an attach that could not resume), the wait continues on the new picture with the time that remains but forgets
// what it saw: changed and settled conditions count from the rebuild, a gone condition must see its text again, and
// every line of the new picture counts as changed after any earlier seq, so text and changed conditions with Since
// can hold on lines that were already there.
package replica
