package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"golang.org/x/term"
)

// spinner is the live line's animation, a frame per redraw.
var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// redraw is how often the live line is drawn again.
const redraw = 100 * time.Millisecond

// What the live line sends a terminal.
const (
	hideCursor = "\x1b[?25l"
	showCursor = "\x1b[?25h"
	clearLine  = "\r\x1b[2K"
)

// live is one line at the bottom of a terminal that redraws itself: a spinner
// and what siphon is doing. Lines printed through it go above it. What the line
// says is asked for only by its own goroutine, so a caller may hold a lock that
// takes.
type live struct {
	w     io.Writer
	width func() int

	mu     sync.Mutex
	status func() string
	drawn  string
	frame  int

	stop chan struct{}
	done chan struct{}
}

// newLive returns a live line on w when w is a terminal, and nil otherwise.
func newLive(rt *toolkit.Runtime, w io.Writer) *live {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return nil
	}
	return startLive(rt, w, func() int {
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 0 {
			return cols
		}
		return 80
	})
}

func startLive(rt *toolkit.Runtime, w io.Writer, width func() int) *live {
	l := &live{w: w, width: width, stop: make(chan struct{}), done: make(chan struct{})}
	ticker := rt.SchedulingClock().NewTicker(redraw)
	_, _ = io.WriteString(w, hideCursor)
	go func() {
		defer close(l.done)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C():
				l.tick()
			case <-l.stop:
				return
			}
		}
	}()
	return l
}

// set changes what the line says. status is called at every redraw, so what it
// shows, such as the time taken, keeps moving.
func (l *live) set(status func() string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status = status
}

func (l *live) tick() {
	l.mu.Lock()
	status := l.status
	l.mu.Unlock()
	if status == nil {
		return
	}
	said := status()
	l.mu.Lock()
	defer l.mu.Unlock()
	line := spinner[l.frame%len(spinner)] + " " + said
	l.frame++
	// A line wider than the terminal wraps, and could not be redrawn.
	if most := max(l.width()-1, 1); utf8.RuneCountInString(line) > most {
		line = string([]rune(line)[:most-1]) + "…"
	}
	l.drawn = line
	_, _ = io.WriteString(l.w, clearLine+line)
}

// println prints a line above the live one.
func (l *live) println(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = fmt.Fprintf(l.w, "%s%s\n%s", clearLine, line, l.drawn)
}

// close stops the line and clears it, so what is printed next starts on a clean
// line. It is called once.
func (l *live) close() {
	close(l.stop)
	<-l.done
	_, _ = io.WriteString(l.w, clearLine+showCursor)
}

// bar draws done out of total as a bar width wide.
func bar(done, total, width int) string {
	filled := 0
	if total > 0 {
		filled = min(width, done*width/total)
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}
