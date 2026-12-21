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

// live is one line at the bottom of a terminal that redraws itself: a
// spinner and what siphon is doing. Lines printed through it go above it.
// It exists only at a terminal; elsewhere output is plain lines.
type live struct {
	w     io.Writer
	width func() int

	mu     sync.Mutex
	status func() string
	frame  int
	shown  bool
	closed bool

	stop chan struct{}
	done chan struct{}
}

// newLive returns a live line on w when w is a terminal that can redraw a
// line, and nil otherwise. It starts animating at once.
func newLive(rt *toolkit.Runtime, w io.Writer) *live {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) || !enableVT(f) {
		return nil
	}
	l := &live{w: w, width: func() int {
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 0 {
			return cols
		}
		return 80
	}}
	l.start(rt)
	return l
}

func (l *live) start(rt *toolkit.Runtime) {
	l.stop, l.done = make(chan struct{}), make(chan struct{})
	ticker := rt.SchedulingClock().NewTicker(redraw)
	_, _ = io.WriteString(l.w, "\x1b[?25l") // hide the cursor while drawing
	go func() {
		defer close(l.done)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C():
				l.mu.Lock()
				l.frame++
				l.drawLocked()
				l.mu.Unlock()
			case <-l.stop:
				return
			}
		}
	}()
}

// Set changes what the line says. status is called at every redraw, so
// what it shows, such as time left, keeps moving.
func (l *live) Set(status func() string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.status = status
	l.drawLocked()
}

// Println prints a line above the live one.
func (l *live) Println(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clearLocked()
	_, _ = fmt.Fprintln(l.w, line)
	l.drawLocked()
}

// Close stops the line and clears it, so what is printed next starts on a
// clean line.
func (l *live) Close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	l.mu.Unlock()
	close(l.stop)
	<-l.done
	l.mu.Lock()
	defer l.mu.Unlock()
	l.clearLocked()
	_, _ = io.WriteString(l.w, "\x1b[?25h")
}

func (l *live) drawLocked() {
	if l.closed || l.status == nil {
		return
	}
	line := spinner[l.frame%len(spinner)] + " " + l.status()
	// A line wider than the terminal wraps, and could not be redrawn.
	if max := l.width() - 1; utf8.RuneCountInString(line) > max {
		line = string([]rune(line)[:max-1]) + "…"
	}
	_, _ = io.WriteString(l.w, "\r\x1b[2K"+line)
	l.shown = true
}

func (l *live) clearLocked() {
	if l.shown {
		_, _ = io.WriteString(l.w, "\r\x1b[2K")
		l.shown = false
	}
}

// bar draws done out of total as a bar width wide.
func bar(done, total, width int) string {
	filled := 0
	if total > 0 {
		filled = min(width, done*width/total)
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "]"
}

// countdown writes how long is left until a deadline, as m:ss.
func countdown(left time.Duration) string {
	if left < 0 {
		left = 0
	}
	s := int(left.Round(time.Second) / time.Second)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}
