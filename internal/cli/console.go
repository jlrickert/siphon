package cli

import (
	"bufio"
	"fmt"
	"io"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
)

// console is the run's streams, and the person at the terminal when there is
// one.
type console struct{ rt *toolkit.Runtime }

// out is standard output: results, and nothing else.
func (c console) out() io.Writer { return c.rt.Stream().Out }

// err is standard error: progress, notices and errors.
func (c console) err() io.Writer { return c.rt.Stream().Err }

// interactive reports whether a person can answer: both ends of the terminal
// are theirs.
func (c console) interactive() bool {
	s := c.rt.Stream()
	return s.IsTTY && !s.IsPiped
}

// confirm asks a yes or no question whose answer is yes unless the person says
// no. Nobody at the terminal is a no.
func (c console) confirm(question string) bool {
	if !c.interactive() {
		return false
	}
	_, _ = fmt.Fprint(c.err(), question+" [Y/n] ")
	line, err := bufio.NewReader(c.rt.Stream().In).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "", "y", "yes":
		return true
	}
	return false
}
