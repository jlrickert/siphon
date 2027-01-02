package siphon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/engine"
)

// What is checked of a request before anything is connected to.

// prepareTarget checks a target against its engine, and fills in what the
// engine decides: the default port.
func (c *Client) prepareTarget(t engine.Target) (engine.Target, engine.Engine, error) {
	e, err := c.Engine(t.Kind)
	if err != nil {
		return t, nil, err
	}
	caps := e.Caps()
	if t.Address.Port == 0 && t.Address.Host != "" && caps.DefaultPort != 0 {
		t.Address.Port = caps.DefaultPort
	}
	switch {
	case !t.Via.IsZero() && !caps.Network:
		return t, nil, fmt.Errorf("%w: a %s database is a file and cannot be reached through an SSH host", engine.ErrUnsupported, t.Kind)
	case !caps.Servers && t.Address.Path == "":
		return t, nil, fmt.Errorf("%w: %s names no database file", ErrNoDatabase, t.Label())
	case t.Database != "" && !t.Policy.AllowsDatabase(t.Database):
		return t, nil, fmt.Errorf("%w: %s is not one of the databases %s may use (%s)",
			ErrDatabaseNotAllowed, t.Database, t.Label(), strings.Join(t.Policy.Databases, ", "))
	}
	return t, e, nil
}

// prepareSource is prepareTarget for a database that is read. One that is a
// file must be there already: opening a file that is not makes an empty
// database of it, and a mistyped path would read as an empty database.
func (c *Client) prepareSource(t engine.Target) (engine.Target, engine.Engine, error) {
	t, e, err := c.prepareTarget(t)
	if err != nil {
		return t, nil, err
	}
	return t, e, c.requireFile(t, e.Caps())
}

// requireFile refuses a target whose database is a file that does not
// exist. A server's database is looked for once connected.
func (c *Client) requireFile(t engine.Target, caps engine.Caps) error {
	if caps.Servers {
		return nil
	}
	_, err := c.rt.Stat(t.Address.Path, true)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s has no database file %s", ErrNoSuchDatabase, t.Label(), t.Address.Path)
	}
	return err
}

// requireDatabase refuses a target on a server that names no database.
func requireDatabase(t engine.Target, caps engine.Caps) error {
	if caps.Servers && t.Database == "" {
		return fmt.Errorf("%w: %s is a server, which holds several; name one, as %s:DATABASE", ErrNoDatabase, t.Label(), t.Label())
	}
	return nil
}

// requireNoDir refuses a directory to be made that is there already.
func (c *Client) requireNoDir(dir string) error {
	if _, err := c.rt.Stat(dir, false); err == nil {
		return fmt.Errorf("%w: %s", ErrBackupExists, dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkReading refuses to read from as r says when it cannot be done, and
// settles from, as prepareTarget does. Whether a file is there is the last
// thing asked, by requireFile.
func (c *Client) checkReading(from engine.Target, r reading) (engine.Target, engine.Engine, error) {
	from, e, err := c.prepareTarget(from)
	if err != nil {
		return from, nil, err
	}
	caps := e.Caps()
	if err := requireDatabase(from, caps); err != nil {
		return from, nil, err
	}
	if err := checkRead(r.read, caps, from, r.rows); err != nil {
		return from, nil, err
	}
	if r.keepDefiner && !caps.Definers {
		return from, nil, fmt.Errorf("%w: %s objects have no definers to keep", engine.ErrUnsupported, from.Kind)
	}
	return from, e, checkSelection(r.selection, r.content, r.rows)
}

// checkWriting refuses a destination that cannot be written to, and settles
// it: name is the database of one on a server that names none.
func (c *Client) checkWriting(to engine.Target, name string, create bool) (engine.Target, engine.Engine, error) {
	e, err := c.Engine(to.Kind)
	if err != nil {
		return to, nil, err
	}
	caps := e.Caps()
	if caps.Servers && to.Database == "" {
		to.Database = name
	}
	if to, _, err = c.prepareTarget(to); err != nil {
		return to, nil, err
	}
	if err := requireDatabase(to, caps); err != nil {
		return to, nil, err
	}
	if to.Policy.ReadOnly {
		return to, nil, fmt.Errorf("%w: %s cannot be written to", ErrReadOnly, to.Label())
	}
	if create && !caps.CreateDatabase {
		return to, nil, fmt.Errorf("%w: %s cannot create a database", engine.ErrUnsupported, to.Kind)
	}
	return to, e, nil
}

// checkRead refuses a way of reading the source the engine cannot honour.
func checkRead(read engine.Read, caps engine.Caps, from engine.Target, rows Rows) error {
	switch r := read.(type) {
	case nil:
	case engine.PerTable:
		switch {
		case r.Lock && !caps.Lock:
			return fmt.Errorf("%w: %s cannot lock the tables it reads", engine.ErrUnsupported, from.Kind)
		case r.Lock && from.Policy.ReadOnly:
			return fmt.Errorf("%w: %s is read-only, and locking its tables would hold up everything that writes to them",
				ErrReadOnly, from.Label())
		case r.ChunkRows < 0:
			return fmt.Errorf("%w: chunk rows must not be negative", ErrInvalidRequest)
		case r.ChunkRows > 0 && !caps.ParallelData:
			return fmt.Errorf("%w: %s moves rows one table at a time, so there is nothing to split them for", engine.ErrUnsupported, from.Kind)
		}
	case engine.Snapshot:
		if !caps.Snapshot {
			return fmt.Errorf("%w: %s cannot read a snapshot", engine.ErrUnsupported, from.Kind)
		}
		if !rows.IsZero() {
			return fmt.Errorf("%w: rows cannot be filtered in a snapshot", ErrInvalidRequest)
		}
	default:
		return fmt.Errorf("%w: unknown read %T", ErrInvalidRequest, read)
	}
	return nil
}

// checkJobs refuses a number of jobs there cannot be.
func checkJobs(jobs int) error {
	if jobs < 0 {
		return fmt.Errorf("%w: jobs must not be negative", ErrInvalidRequest)
	}
	return nil
}

// checkRecipients refuses keys a backup cannot be encrypted for.
func checkRecipients(recipients []age.Recipient) error {
	if err := archive.CheckRecipients(recipients...); err != nil {
		return fmt.Errorf("%w: encrypting the backup: %w", ErrInvalidRequest, err)
	}
	return nil
}

// sameDatabase reports whether two targets plainly name one database. The
// same address behind an SSH host is another server.
func (c *Client) sameDatabase(a, b engine.Target) bool {
	if a.Kind != b.Kind || a.Database != b.Database || a.Via != b.Via {
		return false
	}
	if a.Address.Path != "" && b.Address.Path != "" {
		return c.samePath(a.Address.Path, b.Address.Path)
	}
	return a.Address == b.Address
}

// samePath reports whether two paths of the runtime name one file: spelt
// alike once cleaned, alike on the host, or, when both exist, one file
// reached by a link.
func (c *Client) samePath(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	hostA, errA := c.rt.HostPath(a)
	hostB, errB := c.rt.HostPath(b)
	if errA == nil && errB == nil && hostA == hostB {
		return true
	}
	infoA, errA := c.rt.Stat(a, true)
	infoB, errB := c.rt.Stat(b, true)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
