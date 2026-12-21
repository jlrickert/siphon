//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	osexec "os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/clock"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/cli"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/ops"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

// This is siphon from end to end, as a person uses it, on the stack: the
// command line (cli.Run) with a terminal of the test's own, an agent run
// with siphon agent run on a vault and a socket of the test's own, and the
// real servers and client tools. The password is one the test makes up,
// for users the test makes, so that wherever it turns up is a leak: it
// must be in no process's arguments or environment while the commands run
// (/proc is read over and over), in no file under /tmp, and in nothing
// siphon prints.
//
// The test reads shop on the sources through users that may only read it,
// and writes only databases of its own on the destinations.

var build = cli.Build{Version: "e2e", License: "license\n"}

// cheapVault keeps the test's vault quick to make.
var cheapVault = cli.WithOps(func(o *ops.Options) { o.VaultParams = secret.Params{Time: 1, Memory: 64, Threads: 1} })

// agentWait is how long the agent waits to be unlocked and answered: the
// test's approver answers at once, and a locked agent says no after it.
const agentWait = 5 * time.Second

const (
	// user is the test's own user on every server.
	user = "t_e2e_siphon"
	// vaultPassphrase opens the test's vault.
	vaultPassphrase = "the e2e vault passphrase"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// madeUpPassword is a password nothing else has.
func madeUpPassword(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "e2e-" + hex.EncodeToString(b)
}

// engineCase is one engine on the stack: its source and destination
// servers, and how the test makes its user and databases there.
type engineCase struct {
	name     string // the connections' prefix, maria or pg
	kind     string
	src, dst string // the servers' hosts
	// prepare makes the test's user on both servers, granted shop on the
	// source and allowed the destination databases, which do not exist.
	prepare func(t *testing.T, password string, databases []string)
}

var engines = []engineCase{
	{name: "maria", kind: "mariadb", src: "maria-src", dst: "maria-dst", prepare: prepareMariaDB},
	{name: "pg", kind: "postgresql", src: "pg-src", dst: "pg-dst", prepare: preparePostgres},
}

func mariaRoot(t *testing.T, host string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", "root:rootpass@tcp("+host+":3306)/")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mariaExec(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, s := range statements {
		_, err := db.ExecContext(context.Background(), s)
		require.NoError(t, err, s)
	}
}

// prepareMariaDB makes the user on maria-src, logging in with
// mysql_native_password and allowed to read shop, and on maria-dst with
// ed25519, allowed the test's databases: both of the agent's handshakes.
func prepareMariaDB(t *testing.T, password string, databases []string) {
	src := mariaRoot(t, "maria-src")
	mariaExec(t, src,
		"CREATE OR REPLACE USER "+user+"@'%' IDENTIFIED VIA mysql_native_password USING PASSWORD('"+password+"')",
		"GRANT SELECT, SHOW VIEW, TRIGGER, EVENT, LOCK TABLES ON shop.* TO "+user+"@'%'",
	)
	t.Cleanup(func() { _, _ = src.Exec("DROP USER IF EXISTS " + user + "@'%'") })

	dst := mariaRoot(t, "maria-dst")
	_, _ = dst.Exec("INSTALL SONAME 'auth_ed25519'") // an error when it is installed already
	drop := func() {
		for _, d := range databases {
			_, _ = dst.Exec("DROP DATABASE IF EXISTS `" + d + "`")
		}
	}
	drop()
	mariaExec(t, dst, "CREATE OR REPLACE USER "+user+"@'%' IDENTIFIED VIA ed25519 USING PASSWORD('"+password+"')")
	for _, d := range databases {
		mariaExec(t, dst, "GRANT ALL ON `"+d+"`.* TO "+user+"@'%'")
	}
	t.Cleanup(func() {
		drop()
		_, _ = dst.Exec("DROP USER IF EXISTS " + user + "@'%'")
	})
}

// pgAdmin is the stack's superuser on host, in database.
func pgAdmin(t *testing.T, host, database string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, "host="+host+" port=5432 user=siphon password=siphonpass sslmode=disable dbname="+database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

func pgExec(t *testing.T, conn *pgx.Conn, statements ...string) {
	t.Helper()
	for _, s := range statements {
		_, err := conn.Exec(context.Background(), s)
		require.NoError(t, err, s)
	}
}

// dropPgRole removes the user from a server: what it was granted in shop
// (on the source), and then the role.
func dropPgRole(t *testing.T, host string, shop bool) {
	ctx := context.Background()
	admin := pgAdmin(t, host, "postgres")
	var exists bool
	require.NoError(t, admin.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)", user).Scan(&exists))
	if !exists {
		return
	}
	if shop {
		_, _ = pgAdmin(t, host, "shop").Exec(ctx, "DROP OWNED BY "+user)
	}
	_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+user)
}

// preparePostgres makes the user on pg-src, allowed to read shop, and on
// pg-dst, allowed to make databases (SCRAM on both).
func preparePostgres(t *testing.T, password string, databases []string) {
	dropPgRole(t, "pg-src", true)
	pgExec(t, pgAdmin(t, "pg-src", "postgres"), "CREATE ROLE "+user+" LOGIN PASSWORD '"+password+"'")
	pgExec(t, pgAdmin(t, "pg-src", "shop"),
		"GRANT SELECT ON ALL TABLES IN SCHEMA public TO "+user,
		"GRANT SELECT ON ALL SEQUENCES IN SCHEMA public TO "+user,
	)
	t.Cleanup(func() { dropPgRole(t, "pg-src", true) })

	admin := pgAdmin(t, "pg-dst", "postgres")
	drop := func() {
		for _, d := range databases {
			_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS "`+d+`" WITH (FORCE)`)
		}
	}
	drop()
	dropPgRole(t, "pg-dst", false)
	pgExec(t, admin, "CREATE ROLE "+user+" LOGIN CREATEDB PASSWORD '"+password+"'")
	t.Cleanup(func() {
		drop()
		dropPgRole(t, "pg-dst", false)
	})
}

// approver is the person who answers the agent: yes unless told to say
// no. It remembers every question.
type approver struct {
	mu     sync.Mutex
	refuse bool
	asked  []string
}

func (a *approver) Approve(_ context.Context, p broker.Prompt) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, p.Text)
	return !a.refuse, nil
}

func (a *approver) sayNo(no bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = no
}

func (a *approver) questions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.asked...)
}

// syncBuffer is a buffer the agent writes while the test reads.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// home is the person's: a configuration, a vault and an agent socket of
// the test's own, and everything siphon printed.
type home struct {
	t        *testing.T
	dir      string
	config   string
	socket   string
	password string

	mu      sync.Mutex
	printed []string
}

func newHome(t *testing.T, password string, dst map[string][]string) *home {
	t.Helper()
	dir := t.TempDir()
	socketDir, err := os.MkdirTemp("/tmp", "siphon-e2e-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })

	var cfg strings.Builder
	fmt.Fprintf(&cfg, "backup_dir: %s\nconnections:\n", filepath.Join(dir, "backups"))
	for _, e := range engines {
		fmt.Fprintf(&cfg, "  %[1]s-src:\n    engine: %[2]s\n    host: %[3]s\n    user: %[4]s\n    database: shop\n    secret: %[1]s-src\n    readonly: true\n",
			e.name, e.kind, e.src, user)
		fmt.Fprintf(&cfg, "  %[1]s-dst:\n    engine: %[2]s\n    host: %[3]s\n    user: %[4]s\n    secret: %[1]s-dst\n    databases: [%[5]s]\n",
			e.name, e.kind, e.dst, user, strings.Join(dst[e.name], ", "))
	}
	config := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(config, []byte(cfg.String()), 0o600))
	return &home{t: t, dir: dir, config: config, socket: filepath.Join(socketDir, "agent.sock"), password: password}
}

// runtime is a process of the person's: a runtime on the machine's files,
// whose environment names the vault and the agent's socket and nothing
// else of siphon's, on the machine's clock.
func (h *home) runtime(out, errOut io.Writer) *toolkit.Runtime {
	h.t.Helper()
	rt, err := toolkit.NewTestRuntime("", h.dir, "root")
	require.NoError(h.t, err)
	// The machine's clock: the agent's waits run out by it.
	require.NoError(h.t, rt.SetClock(clock.OsClock{}))
	require.NoError(h.t, rt.Set("PATH", os.Getenv("PATH")))
	require.NoError(h.t, rt.Set(ops.EnvVault, filepath.Join(h.dir, "vault")))
	require.NoError(h.t, rt.Set(ops.EnvAgentSocket, h.socket))
	require.NoError(h.t, rt.SetStream(&toolkit.Stream{In: &bytes.Buffer{}, Out: out, Err: errOut}))
	return rt
}

// run runs one siphon command line, and keeps what it printed. Only the
// options given can answer a prompt; without them there is no terminal.
func (h *home) run(opts []cli.Option, args ...string) (string, string, error) {
	h.t.Helper()
	var out, errOut bytes.Buffer
	rt := h.runtime(&out, &errOut)
	err := cli.Run(testContext(h.t), rt, build, append([]string{"--config", h.config}, args...), append([]cli.Option{cheapVault}, opts...)...)
	h.mu.Lock()
	h.printed = append(h.printed, out.String(), errOut.String())
	h.mu.Unlock()
	require.NotContains(h.t, out.String()+errOut.String(), h.password, "siphon %s printed the password", strings.Join(args, " "))
	return out.String(), errOut.String(), err
}

// ok runs a command that must succeed.
func (h *home) ok(args ...string) string {
	h.t.Helper()
	out, errOut, err := h.run(nil, args...)
	require.NoError(h.t, err, "siphon %s\n%s", strings.Join(args, " "), errOut)
	return out
}

// terminal answers prompts in turn, as a person at a terminal would.
func terminal(replies ...string) cli.Option {
	var mu sync.Mutex
	return cli.WithSecretReader(func(prompt string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		if len(replies) == 0 {
			return nil, fmt.Errorf("the test has no answer to %q", prompt)
		}
		r := replies[0]
		replies = replies[1:]
		return []byte(r), nil
	})
}

// startAgent runs siphon agent run, as a person would in a terminal of its
// own, with the test's approver; it is stopped when the test ends.
func (h *home) startAgent(ask *approver) *syncBuffer {
	h.t.Helper()
	log := &syncBuffer{}
	rt := h.runtime(log, log)
	done := make(chan error, 1)
	go func() {
		done <- cli.Run(context.Background(), rt, build, []string{"--config", h.config, "agent", "run", "--wait", agentWait.String()},
			cheapVault, cli.WithApprover(ask), cli.WithHarden(func() error { return nil }))
	}()
	h.t.Cleanup(func() {
		_, _, _ = h.run(nil, "agent", "stop")
		select {
		case err := <-done:
			require.NoError(h.t, err)
		case <-time.After(30 * time.Second):
			h.t.Error("the agent did not stop")
		}
	})
	require.Eventually(h.t, func() bool {
		_, _, err := h.run(nil, "agent", "status")
		return err == nil
	}, 15*time.Second, 25*time.Millisecond, "the agent did not start: %s", log.String())
	return log
}

// watcher looks for the password in every process's arguments and
// environment, and in the files under /tmp, until it is stopped.
type watcher struct {
	secret []byte
	stop   chan struct{}
	done   chan struct{}

	mu        sync.Mutex
	leaks     map[string]bool
	tools     map[string]bool
	procScans int
	tmpScans  int
}

// clientTools are the programs siphon runs that would take a password.
var clientTools = map[string]bool{"mariadb": true, "mariadb-dump": true, "mysql": true, "mysqldump": true, "psql": true, "pg_dump": true}

func watch(secret string) *watcher {
	w := &watcher{
		secret: []byte(secret), stop: make(chan struct{}), done: make(chan struct{}),
		leaks: map[string]bool{}, tools: map[string]bool{},
	}
	go func() {
		defer close(w.done)
		lastTmp := time.Time{}
		for {
			select {
			case <-w.stop:
				return
			default:
			}
			w.scanProcesses()
			if time.Since(lastTmp) > 100*time.Millisecond {
				w.scanTmp()
				lastTmp = time.Now()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return w
}

func (w *watcher) leak(where string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.leaks[where] = true
}

// scanProcesses reads the arguments and environment of every process the
// container has. A process that ends while it is read is skipped.
func (w *watcher) scanProcesses() {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		pid := e.Name()
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		cmdline, err := os.ReadFile("/proc/" + pid + "/cmdline")
		if err != nil || len(cmdline) == 0 {
			continue
		}
		program := filepath.Base(string(bytes.SplitN(cmdline, []byte{0}, 2)[0]))
		if bytes.Contains(cmdline, w.secret) {
			w.leak("the arguments of " + program + " (pid " + pid + ")")
		}
		if environ, err := os.ReadFile("/proc/" + pid + "/environ"); err == nil && bytes.Contains(environ, w.secret) {
			w.leak("the environment of " + program + " (pid " + pid + ")")
		}
		if clientTools[program] {
			w.mu.Lock()
			w.tools[program] = true
			w.mu.Unlock()
		}
	}
	w.mu.Lock()
	w.procScans++
	w.mu.Unlock()
}

// scanTmp reads every regular file under /tmp. The work directories of go
// itself (go-build*) are left out: they hold the compiled tests and nothing
// a run writes.
func (w *watcher) scanTmp() {
	_ = filepath.WalkDir("/tmp", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), "go-build") {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() && fileHolds(path, w.secret) {
			w.leak("the file " + path)
		}
		return nil
	})
	w.mu.Lock()
	w.tmpScans++
	w.mu.Unlock()
}

// fileHolds reads path in pieces, each overlapping the last by the length
// of secret, so a large file is never read whole.
func fileHolds(path string, secret []byte) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 1<<16)
	keep := 0
	for {
		n, err := f.Read(buf[keep:])
		if bytes.Contains(buf[:keep+n], secret) {
			return true
		}
		if err != nil {
			return false
		}
		if total := keep + n; total >= len(secret) {
			keep = len(secret) - 1
			copy(buf, buf[total-keep:total])
		} else {
			keep = total
		}
	}
}

// finish stops the watcher, looks through /tmp once more, and says what
// it saw.
func (w *watcher) finish(t *testing.T) {
	t.Helper()
	close(w.stop)
	<-w.done
	w.scanTmp()
	w.mu.Lock()
	defer w.mu.Unlock()
	leaks := keys(w.leaks)
	tools := keys(w.tools)
	t.Logf("no-password check: %d reads of every process's arguments and environment, %d of every file under /tmp; client tools seen running: %s",
		w.procScans, w.tmpScans, strings.Join(tools, ", "))
	require.Empty(t, leaks, "the password was found in these")
	require.NotEmpty(t, tools, "no client tool was seen running, so its arguments and environment were not checked")
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// count is the number in the one row and column of a CSV query result.
func count(t *testing.T, csv string) int {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(csv), "\n")
	require.Len(t, lines, 2, csv)
	n, err := strconv.Atoi(strings.TrimSpace(lines[1]))
	require.NoError(t, err, csv)
	return n
}

// TestEndToEnd keeps each server's password in the vault with secret set
// --for, runs the agent, and then tests, inspects, transfers, backs up and
// restores MariaDB and PostgreSQL through it, with nothing of siphon's
// ever holding the password but the agent. A refused approval fails the
// command, and nothing is done.
func TestEndToEnd(t *testing.T) {
	if os.Getenv("SIPHON_STACK_STATE") == "" {
		t.Skip("runs in the stack's tools container (mise run test:integration)")
	}
	password := madeUpPassword(t)
	databases := map[string][]string{}
	for _, e := range engines {
		databases[e.name] = []string{conformance.Name(t, e.name+"_copy"), conformance.Name(t, e.name+"_restored")}
		e.prepare(t, password, databases[e.name])
	}
	h := newHome(t, password, databases)

	// The passwords go into the vault from the terminal: the first makes
	// the vault, under a passphrase asked twice. Sources are used without
	// asking, destinations after a yes each time.
	first := true
	for _, e := range engines {
		for _, side := range []string{"src", "dst"} {
			name := e.name + "-" + side
			replies := []string{vaultPassphrase}
			if first {
				replies = append(replies, vaultPassphrase)
				first = false
			}
			args := []string{"secret", "set", name, "--for", name}
			if side == "src" {
				args = append(args, "--policy", "allow")
			}
			out, errOut, err := h.run([]cli.Option{terminal(append(replies, password)...)}, args...)
			require.NoError(t, err, errOut)
			require.Contains(t, out, "Kept "+name)
		}
	}
	vault, err := os.ReadFile(filepath.Join(h.dir, "vault"))
	require.NoError(t, err)
	require.NotContains(t, string(vault), password, "the vault keeps the password sealed")

	ask := &approver{}
	agentLog := h.startAgent(ask)
	_, _, err = h.run([]cli.Option{terminal(vaultPassphrase)}, "agent", "unlock")
	require.NoError(t, err)

	w := watch(password)
	for _, e := range engines {
		src, dst := e.name+"-src", e.name+"-dst"
		copyDB, restored := databases[e.name][0], databases[e.name][1]
		t.Run(e.name, func(t *testing.T) {
			out := h.ok("conn", "test", src, dst)
			require.Equal(t, 2, strings.Count(out, " ok "), out)

			out = h.ok("inspect", src)
			for _, table := range []string{"customers", "orders", "order_items", "products"} {
				require.Contains(t, out, table)
			}

			sourceRows := count(t, h.ok("sql", src, "SELECT COUNT(*) AS n FROM order_items", "--format", "csv"))
			require.Positive(t, sourceRows, "the seed is loaded (mise run seed)")

			out = h.ok("transfer", "--from", src, "--to", dst+":"+copyDB, "--create-database")
			require.Contains(t, out, "Copied "+src+" into "+dst)
			require.Equal(t, sourceRows, count(t, h.ok("sql", dst+":"+copyDB, "SELECT COUNT(*) AS n FROM order_items", "--format", "csv")))

			h.ok("backup", "create", "--from", dst+":"+copyDB, "--name", e.name+"-copy")
			require.Contains(t, h.ok("backup", "list"), e.name+"-copy")
			h.ok("backup", "verify", e.name+"-copy")

			h.ok("restore", "--from", e.name+"-copy", "--to", dst+":"+restored, "--create-database")
			require.Equal(t, sourceRows, count(t, h.ok("sql", dst+":"+restored, "SELECT COUNT(*) AS n FROM order_items", "--format", "csv")))

			// A no from the person at the agent fails the command cleanly:
			// an error that says so, and nothing done.
			ask.sayNo(true)
			defer ask.sayNo(false)
			out, errOut, err := h.run(nil, "transfer", "--from", src, "--to", dst+":"+copyDB, "--no-backup", "--json")
			require.Error(t, err)
			require.Contains(t, out, `"ok": false`)
			require.Contains(t, out, `"code": "agent-refused"`, out)
			require.NotContains(t, errOut, "panic")
			require.NotContains(t, out+errOut, "Copied")

			out, errOut, err = h.run(nil, "conn", "test", dst)
			require.Error(t, err)
			require.NotContains(t, out, " ok ")
			require.Contains(t, out+errOut, "refused")
			ask.sayNo(false)

			// The source was never asked about: its entry allows.
			require.Equal(t, sourceRows, count(t, h.ok("sql", dst+":"+copyDB, "SELECT COUNT(*) AS n FROM order_items", "--format", "csv")))
		})
	}
	w.finish(t)

	questions := ask.questions()
	require.NotEmpty(t, questions)
	joined := strings.Join(questions, "\n")
	for _, e := range engines {
		require.NotContains(t, joined, user+"@"+e.src, "a source's entry allows: nobody is asked")
		require.Contains(t, joined, user+"@"+e.dst)
	}
	require.Contains(t, joined, "siphon transfer", "the question says what asked, in its own words")

	_, _, err = h.run(nil, "agent", "lock")
	require.NoError(t, err)
	out, errOut, err := h.run(nil, "conn", "test", "maria-src", "--json")
	require.Error(t, err, "a locked agent logs nobody in")
	require.Contains(t, out, `"code": "agent-timeout"`, out)
	require.Contains(t, out, "the agent is locked")
	require.Contains(t, errOut, "Waiting for the agent to be unlocked")

	h.mu.Lock()
	printed := strings.Join(h.printed, "\n")
	h.mu.Unlock()
	require.NotContains(t, printed, password)
	require.NotContains(t, agentLog.String(), password, "the agent's log")
}

// The watcher finds what it looks for: a process that has the secret in
// its arguments, one that has it in its environment, and a file under
// /tmp. Without this, TestEndToEnd's checks could pass by seeing nothing.
func TestWatcherFindsALeak(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs /proc")
	}
	canary := madeUpPassword(t)
	w := watch(canary)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inArgs := osexec.CommandContext(ctx, "sh", "-c", "sleep 30", "sh", canary)
	inEnv := osexec.CommandContext(ctx, "sleep", "30")
	inEnv.Env = []string{"CANARY=" + canary}
	for _, cmd := range []*osexec.Cmd{inArgs, inEnv} {
		require.NoError(t, cmd.Start())
		defer func() { cancel(); _ = cmd.Wait() }()
	}
	file, err := os.CreateTemp("/tmp", "siphon-e2e-canary-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.Remove(file.Name()) })
	// Past the first piece fileHolds reads, and across two of them.
	_, err = file.Write(append(bytes.Repeat([]byte{'x'}, 1<<16-len(canary)/2), canary...))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		found := map[string]bool{}
		for leak := range w.leaks {
			switch {
			case strings.HasPrefix(leak, "the arguments of sh"):
				found["args"] = true
			case strings.HasPrefix(leak, "the environment of sleep"):
				found["env"] = true
			case leak == "the file "+file.Name():
				found["file"] = true
			}
		}
		return len(found) == 3
	}, 10*time.Second, 10*time.Millisecond)
	close(w.stop)
	<-w.done
}
