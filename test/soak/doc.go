// Package soak runs wisp's soak test: many sessions with the terminal engine inside holder processes, driven for a
// long time while the manager is killed and restarted, holders are upgraded to another build, single holders are
// killed, sessions are locked and unlocked, and recordings rotate. It checks continuously that no output is lost or
// duplicated except across reported gaps, that every input is echoed, that screens match what the programs drew,
// that sessions survive manager crashes, and that no process or file descriptor leaks; it samples every process's
// memory every 30 seconds.
//
// The driver and the programs it runs inside sessions live in one binary, built from test/soak/cmd/soak. See
// README.md for how to run it on the reference machine. The soak test runs on Linux only.
package soak
