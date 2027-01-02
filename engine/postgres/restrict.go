package postgres

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
)

// What takes psql in and out of its restricted mode, in which the command out
// of it, with the key that was given on the way in, is the only one of its own
// that it obeys.
const (
	restrictCommand   = `\restrict `
	unrestrictCommand = `\unrestrict `
)

// restrict copies what a backup holds from r to w for a psql that is to run
// nothing in it but SQL. psql has commands of its own, to run a program among
// them, and a backup may be somebody else's. Since 17.6 and the releases of
// that day pg_dump locks them out, with a key that whoever wrote the backup
// knows, and the rows of a split table have no lock. So each stream gets one
// with a new key, in place of its own.
func restrict(r io.Reader, w io.Writer) error {
	if _, err := io.WriteString(w, restrictCommand+rand.Text()+"\n"); err != nil {
		return err
	}
	reader := bufio.NewReaderSize(r, 64<<10)
	out := &tailWriter{w: w}
	key := ""
	for key == "" {
		// A line longer than the buffer is none of a dump's first ones.
		line, err := reader.ReadSlice('\n')
		text := strings.TrimRight(string(line), "\r\n")
		if own, ok := strings.CutPrefix(text, restrictCommand); ok {
			key = own
		} else if _, err := out.Write(line); err != nil {
			return err
		}
		if err == io.EOF {
			break
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
		if err != nil || !preamble(text) {
			break
		}
	}
	if _, err := io.Copy(out, reader); err != nil {
		return err
	}
	if key != "" {
		out.dropLine(unrestrictCommand + key)
	}
	return out.flush()
}

// tailSize is more than a dump has after its last statement.
const tailSize = 4 << 10

// tailWriter holds the end of what is written back until flush.
type tailWriter struct {
	w    io.Writer
	held []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.held = append(t.held, p...)
	if over := len(t.held) - tailSize; over > tailSize {
		if _, err := t.w.Write(t.held[:over]); err != nil {
			return 0, err
		}
		t.held = append(t.held[:0], t.held[over:]...)
	}
	return len(p), nil
}

// dropLine takes the last line that is text out of what is held.
func (t *tailWriter) dropLine(text string) {
	at := bytes.LastIndex(t.held, []byte(text))
	if at < 0 || at > 0 && t.held[at-1] != '\n' {
		return
	}
	rest := bytes.TrimPrefix(t.held[at+len(text):], []byte("\r"))
	if len(rest) > 0 && rest[0] != '\n' {
		return
	}
	t.held = append(t.held[:at:at], bytes.TrimPrefix(rest, []byte("\n"))...)
}

func (t *tailWriter) flush() error {
	_, err := t.w.Write(t.held)
	t.held = nil
	return err
}
