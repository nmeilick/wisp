// Package persist keeps ended sessions across manager restarts: their final screen, session object, command records,
// and alerts. It writes to disk, so it is off unless the host turns it on: a [Store] passed as
// service.Config.Persister enables it (feature persist). A manager of a realm without one writes nothing, and
// deletes the files earlier runs kept ([Clear]), so it starts clean, unless service.Config.NoCleanStart says the host
// could not tell whether persistence is on (the wisp command sets it when its config file cannot be read). The wisp
// command turns it on with the config key persist in the [daemon] section, for the server it starts on demand and
// for `wisp daemon run`, or with the --persist flag of `wisp daemon run`.
//
// # What is kept
//
// When a session's program ends (state ended or lost), the store writes one file named after the session's ID into
// its directory, by default SubDir in the realm's state directory. The file holds the final session object, the
// command records and alerts, and the redraw of the terminal, the bytes an attach stream's reset carries, with up to
// Options.MaxHistory rows of scrollback. A redraw rather than an engine snapshot keeps files readable after the
// terminal engine changes. Sessions locked when they end are not kept; one locked after it ended keeps its lock when
// restored, since the manager keeps the locks of the sessions it restores. When the manager ends, it saves the
// sessions that ended but were not saved yet, including those its shutdown stopped. Sessions that still run then are
// not saved: holders keep them running for the next manager, and in-process sessions end with it.
//
// Files are written to a temporary name, synced, and renamed into place, so a crash leaves the old file or the new
// one. They are private to the user: mode 0600 in a 0700 directory on Unix, an access list for the user, SYSTEM, and
// administrators only on Windows. The store keeps at most Options.MaxSessions files, none whose session ended more
// than Options.MaxAge ago, and at most Options.MaxBytes in total; past a bound, the sessions that ended longest ago are
// deleted first, when the manager starts and after each save. Removing a session deletes its file, and so does
// respawning it, until its program ends again.
//
// # File format
//
// The magic "WSPE", a version byte (1), then a gzip stream of the metadata's length as a uvarint, the metadata as
// JSON, and the redraw bytes. Files of another version, damaged files, and files whose name does not match the session
// inside are skipped with a log line and left in place; they never stop the manager.
//
// # Restored sessions
//
// When the manager starts, it registers the kept sessions as ended. They appear in lists, resolve by ID, number, and
// name (a running session with the same name wins, as for any ended session), and answer status, every screen view,
// waits (decided at once against the final picture), command records, alerts, and attach streams that deliver the
// final picture and the exit, then end. They can be removed. Input, resize, recordings, and the writer role fail with
// ended, as on any ended session. Ack succeeds and changes nothing. Patch, alert changes, and respawn fail with
// unsupported: nothing of the program is left to restart, so start it again as a new session.
package persist
