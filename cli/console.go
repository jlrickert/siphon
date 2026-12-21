package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/ops"
	"golang.org/x/term"
)

// Console is the person at the terminal, when there is one: the streams,
// whether both ends are a terminal, reading a secret without echo, and the
// live line.
type Console struct {
	rt         *toolkit.Runtime
	readSecret func(prompt string) ([]byte, error)
}

func newConsole(rt *toolkit.Runtime, readSecret func(string) ([]byte, error)) *Console {
	return &Console{rt: rt, readSecret: readSecret}
}

// Out is standard output: results, and nothing else.
func (c *Console) Out() io.Writer { return c.rt.Stream().Out }

// Err is standard error: progress, notices, waits and errors.
func (c *Console) Err() io.Writer { return c.rt.Stream().Err }

// Interactive reports whether a person can answer: both ends of the
// terminal are theirs.
func (c *Console) Interactive() bool {
	s := c.rt.Stream()
	return s.IsTTY && !s.IsPiped
}

// CanAsk reports whether a secret can be asked for.
func (c *Console) CanAsk() bool {
	if c.readSecret != nil {
		return true
	}
	_, ok := c.rt.Stream().In.(*os.File)
	return ok && c.Interactive()
}

// AskSecret asks for something secret at the terminal, without echo. It
// refuses when standard input is not a terminal: what a pipe can send, a
// program can too.
func (c *Console) AskSecret(prompt string) ([]byte, error) {
	if c.readSecret != nil {
		return c.readSecret(prompt)
	}
	stream := c.rt.Stream()
	terminal, ok := stream.In.(*os.File)
	if !ok || !c.Interactive() {
		return nil, ops.ErrNoTerminal
	}
	_, _ = fmt.Fprint(stream.Err, prompt)
	secret, err := term.ReadPassword(int(terminal.Fd()))
	_, _ = fmt.Fprintln(stream.Err)
	return secret, err
}

// Confirm asks a yes or no question whose answer is yes unless the person
// says no. Nobody at the terminal is a no.
func (c *Console) Confirm(question string) bool {
	if !c.Interactive() {
		return false
	}
	stream := c.rt.Stream()
	_, _ = fmt.Fprint(stream.Err, question+" [Y/n] ")
	line, err := bufio.NewReader(stream.In).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes"
}

// Live returns a live line on standard error when it is a terminal that
// can redraw a line, and nil otherwise.
func (c *Console) Live() *live { return newLive(c.rt, c.Err()) }
