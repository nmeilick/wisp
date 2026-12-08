// Package vt is Ghostty's terminal engine (libghostty-vt) translated to pure Go.
//
// Write a program's output into a Terminal and read the screen back: cells
// and rows, a RenderState for drawing, a Formatter for plain text, VT, or
// HTML, and snapshots that restore the complete state later. The running
// program's requests (replies to queries, title changes, clipboard access,
// shell integration events, and more) reach the host through optional effect
// interfaces; see effects.go.
//
// Each Terminal runs in its own engine instance whose memory lives outside
// the Go heap, is capped, and is released at once by Close. A Terminal is not
// safe for concurrent use.
//
// Version names the libghostty-vt release it translates. See README.md for
// updating, the memory model, and why recursion in the translated engine is
// bounded.
package vt
