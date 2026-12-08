// Package session runs one wisp session in the current process: a program on a PTY, or a bridge whose bytes come
// from a feed stream, with its terminal, waits, input batches, attach streams, and limits. A [Session] implements
// wisp.Session without crash survival; holders wrap it to survive the managing process.
//
// One goroutine owns the session's terminal. Every read (status, screens, wait checks) and every change (output,
// resizes, input bookkeeping) runs on it, so a screen's text, size, cursor, and seq always describe one moment.
// Writes to the program run outside it, under the session's write lock, so a program that stops reading never
// blocks reads.
package session
