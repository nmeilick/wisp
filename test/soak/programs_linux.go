package soak

import (
	"bufio"
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// GenMode is how a generator writes its lines.
type GenMode string

// Generator modes.
const (
	GenSteady GenMode = "steady" // Rate lines a second, forever
	GenFlood  GenMode = "flood"  // a slow trickle with floods of tens of thousands of lines at random times
	GenExit   GenMode = "exit"   // Lines lines at Rate, then the X line, then exit with Code
)

// GenConfig configures the generator program that runs inside sessions.
type GenConfig struct {
	Mode  GenMode
	Rate  int // lines a second
	Lines int // GenExit: lines before exiting
	Code  int // GenExit: exit code
	Width int // lines stay shorter than this
}

// Gen writes sequence-numbered lines to standard output until the terminal goes away (or, in GenExit mode, until
// it has written its lines) and returns the exit code.
func Gen(c GenConfig) int {
	// Eight random bytes: a session respawned thousands of times must never see a run name twice, which three
	// bytes did not guarantee.
	var id [8]byte
	_, _ = crand.Read(id[:])
	run := hex.EncodeToString(id[:])
	if c.Width <= 0 {
		c.Width = 80
	}
	if c.Rate <= 0 {
		c.Rate = 10
	}
	w := bufio.NewWriterSize(os.Stdout, 64<<10)
	var n uint64
	var buf []byte
	write := func(k int) bool {
		for range k {
			n++
			buf = genLine(buf[:0], run, n, c.Width)
			if _, err := w.Write(buf); err != nil {
				return false
			}
		}
		return w.Flush() == nil
	}
	const tick = 20 * time.Millisecond
	t := time.NewTicker(tick)
	defer t.Stop()
	// Lines are due at Rate a second since start, counted from base; a flood restarts the pacing after it.
	start, base := time.Now(), uint64(0)
	nextFlood := time.Now().Add(randDur(20*time.Second, 90*time.Second))
	for {
		<-t.C
		if c.Mode == GenFlood && time.Now().After(nextFlood) {
			if !write(50_000 + rand.IntN(350_000)) {
				return 0
			}
			nextFlood = time.Now().Add(randDur(30*time.Second, 120*time.Second))
			start, base = time.Now(), n
		}
		due := base + uint64(time.Since(start).Seconds()*float64(c.Rate))
		if c.Mode == GenExit && due > uint64(c.Lines) {
			due = uint64(c.Lines)
		}
		if due > n && !write(int(due-n)) {
			return 0
		}
		if c.Mode == GenExit && n >= uint64(c.Lines) {
			fmt.Fprintf(w, "X %s %d\n", run, c.Code)
			_ = w.Flush()
			return c.Code
		}
	}
}

func randDur(lo, hi time.Duration) time.Duration {
	return lo + time.Duration(rand.Int64N(int64(hi-lo)+1))
}

// TUI runs a full-screen program in the alternate screen: every "n" on standard input draws the next frame,
// a size change redraws the current frame at the new size, and "q" quits. What each frame shows is tuiRows, with
// colors the plain view drops.
func TUI(id string) int {
	in := int(os.Stdin.Fd())
	if t, err := unix.IoctlGetTermios(in, unix.TCGETS); err == nil {
		raw := *t
		raw.Lflag &^= unix.ECHO | unix.ICANON | unix.ISIG | unix.IEXTEN
		raw.Iflag &^= unix.ICRNL | unix.IXON
		raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
		_ = unix.IoctlSetTermios(in, unix.TCSETS, &raw)
	}
	out := bufio.NewWriterSize(os.Stdout, 64<<10)
	frame := 0
	draw := func() bool {
		ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
		if err != nil {
			return false
		}
		cols, rows := int(ws.Col), int(ws.Row)
		out.WriteString("\x1b[?1049h\x1b[?25l\x1b[H")
		// The header goes last, so a frame whose header shows is complete.
		all := tuiRows(id, frame, cols, rows)
		for i := range all {
			r := (i + 1) % len(all)
			text := all[r]
			out.WriteString("\x1b[" + strconv.Itoa(r+1) + ";1H\x1b[2K")
			// Color a stretch of each row; the plain view must show the same text.
			k := (frame + r) % len(text+" ")
			out.WriteString(text[:k])
			out.WriteString("\x1b[1;3" + strconv.Itoa(1+(frame+r)%6) + "m")
			out.WriteString(text[k:])
			out.WriteString("\x1b[0m")
		}
		return out.Flush() == nil
	}
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	keys := make(chan byte, 64)
	go func() {
		b := make([]byte, 64)
		for {
			k, err := os.Stdin.Read(b)
			if err != nil {
				close(keys)
				return
			}
			for _, c := range b[:k] {
				keys <- c
			}
		}
	}()
	if !draw() {
		return 1
	}
	for {
		select {
		case <-winch:
			if !draw() {
				return 1
			}
		case c, ok := <-keys:
			if !ok || c == 'q' {
				out.WriteString("\x1b[?1049l\x1b[?25h")
				_ = out.Flush()
				return 0
			}
			if c == 'n' {
				frame++
				if !draw() {
					return 1
				}
			}
		}
	}
}
