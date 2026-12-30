package fakeengine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/enginekit"
)

// request is one call of the fake protocol, which sessions and the fake
// tools speak to a server, or carry out themselves on a file.
type request struct {
	Op string `json:"op"`

	// hello: who logs in, to which database ("" is the server).
	User             string `json:"user,omitempty"`
	Password         string `json:"password,omitempty"`
	Database         string `json:"database,omitempty"`
	Preauthenticated bool   `json:"preauthenticated,omitempty"`

	// query
	Statement string              `json:"statement,omitempty"`
	Options   engine.QueryOptions `json:"options,omitzero"`
	// execute
	Execute []string `json:"execute,omitempty"`

	// dump, apply, facts, create-database
	Dump       *DumpRequest     `json:"dump,omitempty"`
	Statements []Statement      `json:"statements,omitempty"`
	Tables     []string         `json:"tables,omitempty"`
	Create     *engine.Database `json:"create,omitempty"`
}

type response struct {
	Error      string                        `json:"error,omitempty"`
	NoDatabase bool                          `json:"no_database,omitempty"`
	Version    string                        `json:"version,omitempty"`
	Inventory  *engine.Inventory             `json:"inventory,omitempty"`
	Databases  []engine.Database             `json:"databases,omitempty"`
	Result     *engine.QueryResult           `json:"result,omitempty"`
	Statements []Statement                   `json:"statements,omitempty"`
	Ranges     map[string]enginekit.KeyRange `json:"ranges,omitempty"`
	Identity   string                        `json:"identity,omitempty"`
	Results    []engine.QueryResult          `json:"results,omitempty"`
	// Failed is the statement of execute that failed, from 1, and Why the
	// reason.
	Failed int    `json:"failed,omitempty"`
	Why    string `json:"why,omitempty"`
}

// backend carries out requests: over a connection to a server, or on a
// file.
type backend interface {
	do(ctx context.Context, req request) (*response, error)
	close() error
}

// handle carries out a request on db. It reports whether db changed.
func handle(db *DB, req request) (*response, bool, error) {
	switch req.Op {
	case "inventory":
		return &response{Inventory: db.Inventory()}, false, nil
	case "query":
		result, changed, err := db.run(req.Statement, req.Options)
		if err != nil {
			return nil, false, err
		}
		return &response{Result: result}, changed, nil
	case "execute":
		next, out := db.Clone(), &response{Results: []engine.QueryResult{}}
		for i, statement := range req.Execute {
			result, _, err := next.run(statement, req.Options)
			if err != nil {
				return &response{Failed: i + 1, Why: err.Error()}, false, nil
			}
			out.Results = append(out.Results, *result)
		}
		*db = *next
		return out, true, nil
	case "dump":
		if req.Dump == nil {
			return nil, false, errors.New("dump: nothing asked for")
		}
		statements, err := db.Dump(*req.Dump)
		if err != nil {
			return nil, false, err
		}
		return &response{Statements: statements}, false, nil
	case "apply":
		next, err := db.Apply(req.Statements)
		if err != nil {
			return nil, false, err
		}
		*db = *next
		return &response{}, true, nil
	case "facts":
		ranges := map[string]enginekit.KeyRange{}
		for _, name := range req.Tables {
			t, ok := db.Tables[name]
			if !ok || len(t.Def.PrimaryKey) != 1 {
				continue
			}
			c := t.column(t.Def.PrimaryKey[0])
			first := true
			var low, high int64
			for _, row := range t.Rows {
				v, err := strconv.ParseInt(row[c], 10, 64)
				if err != nil {
					continue
				}
				if first || v < low {
					low = v
				}
				if first || v > high {
					high = v
				}
				first = false
			}
			if !first {
				ranges[name] = enginekit.KeyRange{Low: low, High: high}
			}
		}
		return &response{Ranges: ranges}, false, nil
	}
	return nil, false, fmt.Errorf("unknown request %q", req.Op)
}

// Server is a fake database server: databases in memory, served on a TCP
// port of the loopback address. Sessions and the fake tools reach it the
// way they would a real one, through a Link.
type Server struct {
	// Password, when set, is what every login must give.
	password string
	version  string
	listener net.Listener

	mu        sync.Mutex
	databases map[string]*DB
	logins    []request
	conns     sync.WaitGroup
}

// ServerOptions configures a Server.
type ServerOptions struct {
	// Password, when set, is what every login must give.
	Password string
	// Version is what the server reports. DefaultVersion when empty.
	Version string
}

// StartServer starts a server on the loopback address.
func StartServer(opts ServerOptions) (*Server, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{password: opts.Password, version: opts.Version, listener: l, databases: map[string]*DB{}}
	if s.version == "" {
		s.version = DefaultVersion
	}
	go s.serve()
	return s, nil
}

// Address is where the server listens.
func (s *Server) Address() engine.Address {
	addr := s.listener.Addr().(*net.TCPAddr)
	return engine.Address{Host: addr.IP.String(), Port: addr.Port}
}

// Close stops the server.
func (s *Server) Close() error {
	err := s.listener.Close()
	s.conns.Wait()
	return err
}

// Put makes the server hold db under name, replacing what it held.
func (s *Server) Put(name string, db *DB) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.databases[name] = db.Clone()
}

// Get returns a copy of the database name, and whether there is one.
func (s *Server) Get(name string) (*DB, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	db, ok := s.databases[name]
	if !ok {
		return nil, false
	}
	return db.Clone(), true
}

// Logins returns every login the server was sent, passwords included, for
// tests to check what reached it.
func (s *Server) Logins() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.logins...)
}

func (s *Server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.conns.Go(func() { s.serveConn(conn) })
	}
}

func (s *Server) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	enc := json.NewEncoder(conn)
	reply := func(resp *response, err error) bool {
		if err != nil {
			resp = &response{Error: err.Error(), NoDatabase: errors.Is(err, engine.ErrNoSuchDatabase)}
		}
		return enc.Encode(resp) == nil
	}
	database := ""
	loggedIn := false
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var req request
		if err := json.Unmarshal(line, &req); err != nil {
			reply(nil, fmt.Errorf("bad request: %w", err))
			return
		}
		if !loggedIn {
			if req.Op != "hello" {
				reply(nil, errors.New("log in first"))
				return
			}
			if err := s.login(req); err != nil {
				reply(nil, err)
				return
			}
			loggedIn, database = true, req.Database
			if !reply(&response{Version: s.version}, nil) {
				return
			}
			continue
		}
		if !reply(s.handle(database, req)) {
			return
		}
	}
}

func (s *Server) login(req request) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logins = append(s.logins, req)
	if s.password != "" && (req.Preauthenticated || req.Password != s.password) {
		return fmt.Errorf("access denied for user %s", req.User)
	}
	if req.Database != "" {
		if _, ok := s.databases[req.Database]; !ok {
			return fmt.Errorf("%s: %w", req.Database, engine.ErrNoSuchDatabase)
		}
	}
	return nil
}

func (s *Server) handle(database string, req request) (*response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch req.Op {
	case "version":
		return &response{Version: s.version}, nil
	case "identity":
		return &response{Identity: s.listener.Addr().String() + "/" + database}, nil
	case "databases":
		out := []engine.Database{}
		for _, name := range sortedKeys(s.databases) {
			db := s.databases[name]
			out = append(out, engine.Database{Name: name, Size: db.Size(), Charset: db.Charset})
		}
		return &response{Databases: out}, nil
	case "create-database":
		if req.Create == nil || req.Create.Name == "" {
			return nil, errors.New("create-database: no name")
		}
		if _, ok := s.databases[req.Create.Name]; ok {
			return nil, fmt.Errorf("database %s exists", req.Create.Name)
		}
		db := NewDB()
		db.Charset = req.Create.Charset
		s.databases[req.Create.Name] = db
		return &response{}, nil
	case "drop-database":
		if req.Create == nil || s.databases[req.Create.Name] == nil {
			return nil, errors.New("drop-database: no such database")
		}
		delete(s.databases, req.Create.Name)
		return &response{}, nil
	}
	if database == "" {
		return nil, errors.New("no database selected")
	}
	db, ok := s.databases[database]
	if !ok {
		return nil, fmt.Errorf("%s: %w", database, engine.ErrNoSuchDatabase)
	}
	// Work on a copy, so a request that fails part way changes nothing.
	work := db.Clone()
	resp, changed, err := handle(work, req)
	if err != nil {
		return nil, err
	}
	if changed {
		s.databases[database] = work
	}
	return resp, nil
}

// serverBackend is a logged-in connection to a Server.
type serverBackend struct {
	conn net.Conn
	r    *bufio.Reader
	mu   sync.Mutex
}

func dialServer(ctx context.Context, conn net.Conn, hello request) (*serverBackend, error) {
	b := &serverBackend{conn: conn, r: bufio.NewReader(conn)}
	hello.Op = "hello"
	if _, err := b.do(ctx, hello); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return b, nil
}

func (b *serverBackend) do(ctx context.Context, req request) (*response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if deadline, ok := ctx.Deadline(); ok {
		_ = b.conn.SetDeadline(deadline)
	} else {
		_ = b.conn.SetDeadline(time.Time{})
	}
	stop := context.AfterFunc(ctx, func() { _ = b.conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if err := json.NewEncoder(b.conn).Encode(req); err != nil {
		return nil, err
	}
	line, err := b.r.ReadBytes('\n')
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err
	}
	if resp.NoDatabase {
		return nil, fmt.Errorf("%s%w", strings.TrimSuffix(resp.Error, engine.ErrNoSuchDatabase.Error()), engine.ErrNoSuchDatabase)
	}
	if resp.Error != "" {
		return nil, errors.New(resp.Error)
	}
	return &resp, nil
}

func (b *serverBackend) close() error { return b.conn.Close() }

// fileBackend carries out requests on a database file itself. The file is
// locked while it is changed, so processes can share it.
type fileBackend struct {
	path    string
	version string
}

// openFile returns the backend for the file at path, making an empty
// database there when there is none, as a file engine does when it opens a
// file that is missing.
func openFile(path string) (*fileBackend, error) {
	b := &fileBackend{path: path, version: "fake file 1.0"}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if err := withLock(path, func() error {
			if _, err := os.Stat(path); err == nil {
				return nil
			}
			return writeDB(path, NewDB())
		}); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	return b, nil
}

func (b *fileBackend) do(_ context.Context, req request) (*response, error) {
	switch req.Op {
	case "version":
		return &response{Version: b.version}, nil
	case "identity":
		return &response{Identity: b.path}, nil
	case "databases", "create-database", "drop-database":
		return nil, fmt.Errorf("%s: %w", req.Op, engine.ErrUnsupported)
	}
	var resp *response
	err := withLock(b.path, func() error {
		db, err := ReadFile(b.path)
		if err != nil {
			return err
		}
		r, changed, err := handle(db, req)
		if err != nil {
			return err
		}
		resp = r
		if changed {
			return writeDB(b.path, db)
		}
		return nil
	})
	return resp, err
}

func (b *fileBackend) close() error { return nil }

// ReadFile reads the database in the file at path.
func ReadFile(path string) (*DB, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	db := NewDB()
	if err := json.Unmarshal(data, db); err != nil {
		return nil, fmt.Errorf("%s is not a fake database: %w", path, err)
	}
	db.normalize()
	return db, nil
}

// WriteFile writes db into the file at path, under its lock.
func WriteFile(path string, db *DB) error {
	return withLock(path, func() error { return writeDB(path, db) })
}

func writeDB(path string, db *DB) error {
	data, err := json.Marshal(db)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// withLock runs fn holding the lock of the file at path: a directory next
// to it, which only one process can make.
func withLock(path string, fn func() error) error {
	lock := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || time.Now().After(deadline) {
			return fmt.Errorf("locking %s: %w", path, err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	defer func() { _ = os.Remove(lock) }()
	return fn()
}
