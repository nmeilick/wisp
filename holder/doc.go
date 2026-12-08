// Package holder runs one session per process: the holder owns the PTY, the program, the terminal engine, the raw
// output ring, and file recordings, survives the manager that started it, and replaces its own code in place
// (docs/architecture.md sections 5.3 and 5.4). Managers talk to it through package holder/proto.
//
// # Self-upgrade
//
// On Linux and macOS a holder execs a new binary without ending its session. A canary run of the new binary first
// decodes a copy of the state. The holder then freezes the session, hands its state to the manager (or, with a
// manager that keeps none, to a memfd or unlinked file), and execs with the listener, the PTY master, a running
// recording's file, and a way back to the previous binary kept open. The new image restores the session and returns
// to the previous binary when it fails. A manager that dies while it holds the state takes the screen and
// scrollback with it: the session comes back blank, its lost output reported as a gap. Streams end at the exec
// and clients resume them by offset; a lease and a bridge's feed get a grace period to come back. The PTY's slave
// side stays open across the exec so the program never sees it close; a downgrade to a binary older than that rule
// closes it during the exec, and on macOS the program can lose a little output then.
//
// Signals: the holder ignores SIGTERM, SIGHUP, and SIGINT across execve, and package holder/internal/execsig asks
// for them in the new image's first package inits and hands a caught SIGTERM to the holder once it runs. Go's runtime
// installs its own SIGTERM handler while it starts, before any package init, and unblocks the signal, so neither
// an inherited ignore nor a blocked mask covers the time between the two: in a Go program SIGTERM, SIGHUP, and
// SIGINT are never blockable (runtime.blockableSig), and the first thread drops them from the inherited mask in
// minitSignalMask, before initsig, so a SIGTERM kept pending across execve is delivered then: discarded under the
// inherited ignore, fatal without it. A SIGTERM in that window, under a
// millisecond per upgrade, still ends the holder and its session. A SIGTERM during the rest of an upgrade stops the
// program once the upgrade ends, in either image; the old image checks for one again once it ignores the signals and
// gives the exec up if one came. The signal reaches that check through os/signal's own goroutine, so one in the last
// moment before an execve (of an upgrade, or of a return to the previous binary) can still go unnoticed: the session
// then lives on and the stop is lost.
//
// Windows holders cannot exec; they keep their code until their session restarts.
package holder
