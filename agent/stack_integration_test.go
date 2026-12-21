//go:build integration

package agent_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// The stack's databases: user siphon, password siphonpass, database shop.
// These tests only read shop.
const stackPassword = "siphonpass"

// stackServer is a database of the stack, and the entry the vault keeps
// for it.
type stackServer struct {
	entry  string
	target engine.Target
}

func (s stackServer) maria() bool { return s.target.Kind == engine.MariaDB }

// The SSH hop of the stack, as its state volume describes it.
var remoteRoute = engine.SSHRoute{Host: "remote", Port: 22, User: "tunnel"}

func stackTarget(name string, kind engine.Kind, host string, via engine.SSHRoute) engine.Target {
	port := 3306
	if kind == engine.PostgreSQL {
		port = 5432
	}
	return engine.Target{Name: name, Kind: kind, Address: engine.Address{Host: host, Port: port}, User: "siphon", Via: via}
}

var stackServers = []stackServer{
	{"maria-src", stackTarget("maria-src", engine.MariaDB, "maria-src", engine.SSHRoute{})},
	{"maria-dst", stackTarget("maria-dst", engine.MariaDB, "maria-dst", engine.SSHRoute{})},
	{"pg-src", stackTarget("pg-src", engine.PostgreSQL, "pg-src", engine.SSHRoute{})},
	{"pg-dst", stackTarget("pg-dst", engine.PostgreSQL, "pg-dst", engine.SSHRoute{})},
	{"remote-maria", stackTarget("remote-maria", engine.MariaDB, "localhost", remoteRoute)},
	{"remote-pg", stackTarget("remote-pg", engine.PostgreSQL, "localhost", remoteRoute)},
}

// stackAgent runs an agent whose vault holds an entry for every server of
// the stack that needs no yes, one that asks (maria-ask), and two with the
// wrong password.
func stackAgent(t *testing.T, ask *approver) *harness {
	t.Helper()
	h := start(t, agent.Options{Approver: ask, Hopper: sshHopper{}})
	entries := map[string]secret.Entry{}
	for _, s := range stackServers {
		entries[s.entry] = secret.Entry{Bound: bind(t, s.target), Password: []byte(stackPassword), Policy: secret.PolicyAllow}
	}
	entries["maria-ask"] = secret.Entry{Bound: bind(t, stackServers[0].target), Password: []byte(stackPassword)}
	entries["maria-wrong"] = secret.Entry{Bound: bind(t, stackServers[1].target), Password: []byte("not-the-password"), Policy: secret.PolicyAllow}
	entries["pg-wrong"] = secret.Entry{Bound: bind(t, stackServers[3].target), Password: []byte("not-the-password"), Policy: secret.PolicyAllow}
	writeVault(t, h.rt, passphrase, entries)
	h.unlock()
	return h
}

func (h *harness) stackSession(entry string, target engine.Target) (*agent.Session, error) {
	toolSocket := "mysql.sock"
	if target.Kind == engine.PostgreSQL {
		toolSocket = ".s.PGSQL.5432"
	}
	return h.client.Session(context.Background(), agent.SessionRequest{
		Entry: entry, Target: target, Database: "shop", ToolSocket: toolSocket, Purpose: "the agent's integration tests",
	}, nil)
}

// tool runs a client program with an environment that holds no password,
// checks that neither its arguments nor its environment do, and returns
// its standard output.
func tool(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent"}
	for _, s := range append(append([]string{}, cmd.Args...), cmd.Env...) {
		require.NotContains(t, s, stackPassword, "a password in the client's arguments or environment")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func mariaArgs(socket string, args ...string) []string {
	return append([]string{"--no-defaults", "--skip-ssl", "--socket=" + socket, "--user=whoever"}, args...)
}

func pgConn(socket, database string) string {
	return "host=" + filepath.Dir(socket) + " port=5432 user=whoever dbname=" + database
}

// Through a session, every engine's client tools and Go driver log in with
// no password of their own, on every server of the stack: sources,
// destinations, and the ones behind the SSH host.
func TestStack_SessionsServeToolsAndDrivers(t *testing.T) {
	h := stackAgent(t, newApprover(false))
	for _, server := range stackServers {
		t.Run(server.entry, func(t *testing.T) {
			s, err := h.stackSession(server.entry, server.target)
			require.NoError(t, err)
			defer func() { _ = s.Close() }()

			if server.maria() {
				out, err := tool(t, "mariadb", mariaArgs(s.Socket(), "-N", "-e", "SELECT CURRENT_USER(), DATABASE()", "shop")...)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(out, "siphon@"), out)
				require.Contains(t, out, "\tshop\n")

				_, err = tool(t, "mariadb-dump", mariaArgs(s.Socket(), "--no-data", "shop")...)
				require.NoError(t, err)

				db, err := sql.Open("mysql", "whoever@unix("+s.Socket()+")/shop")
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				var database string
				var sum int
				require.NoError(t, db.QueryRow("SELECT DATABASE(), ? + ?", 20, 22).Scan(&database, &sum))
				require.Equal(t, "shop", database)
				require.Equal(t, 42, sum)
				return
			}

			out, err := tool(t, "psql", "-X", "-At", "-c", "SELECT current_user, current_database()", pgConn(s.Socket(), "shop"))
			require.NoError(t, err)
			require.Equal(t, "siphon|shop\n", out)

			_, err = tool(t, "pg_dump", "--schema-only", pgConn(s.Socket(), "shop"))
			require.NoError(t, err)

			// The session is for shop and no other database.
			_, err = tool(t, "psql", "-X", "-At", "-c", "SELECT 1", pgConn(s.Socket(), "postgres"))
			require.ErrorContains(t, err, `this session is for the database "shop"`)

			ctx := context.Background()
			conn, err := pgx.Connect(ctx, pgConn(s.Socket(), "shop")+" sslmode=disable")
			require.NoError(t, err)
			defer func() { _ = conn.Close(ctx) }()
			var user string
			require.NoError(t, conn.QueryRow(ctx, "SELECT current_user").Scan(&user))
			require.Equal(t, "siphon", user)
		})
	}
	require.NotContains(t, h.log.String(), stackPassword)
}

// A person's no is a refusal: no socket is served.
func TestStack_RefusedApproval(t *testing.T) {
	ask := newApprover(false)
	h := stackAgent(t, ask)
	_, err := h.stackSession("maria-ask", stackServers[0].target)
	require.Equal(t, agent.CodeRefused, code(t, err))
	require.Equal(t, 1, ask.count())
	require.Contains(t, ask.last().Text, "mariadb siphon@maria-src:3306")

	ask.set(true, nil)
	s, err := h.stackSession("maria-ask", stackServers[0].target)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	out, err := tool(t, "mariadb", mariaArgs(s.Socket(), "-N", "-e", "SELECT 1")...)
	require.NoError(t, err)
	require.Equal(t, "1\n", out)
}

// An entry is used only for the address it is bound to.
func TestStack_BindingMismatch(t *testing.T) {
	h := stackAgent(t, newApprover(true))
	// maria-src's entry asked for maria-dst.
	_, err := h.stackSession("maria-src", stackServers[1].target)
	require.Equal(t, agent.CodeNotBound, code(t, err))
	require.ErrorContains(t, err, "siphon secret set maria-src --for maria-dst")
	// remote-maria's entry asked for without its SSH host.
	direct := stackServers[4].target
	direct.Via = engine.SSHRoute{}
	_, err = h.stackSession("remote-maria", direct)
	require.Equal(t, agent.CodeNotBound, code(t, err))
}

// A wrong password is reported in the server's words, to the client.
func TestStack_WrongPassword(t *testing.T) {
	h := stackAgent(t, newApprover(true))

	s, err := h.stackSession("maria-wrong", stackServers[1].target)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	_, err = tool(t, "mariadb", mariaArgs(s.Socket(), "-e", "SELECT 1")...)
	require.ErrorContains(t, err, "Access denied for user 'siphon'")
	require.NotContains(t, err.Error(), "not-the-password")
	db, err := sql.Open("mysql", "whoever@unix("+s.Socket()+")/shop")
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	require.ErrorContains(t, db.Ping(), "Access denied for user 'siphon'")

	p, err := h.stackSession("pg-wrong", stackServers[3].target)
	require.NoError(t, err)
	defer func() { _ = p.Close() }()
	_, err = tool(t, "psql", "-X", "-c", "SELECT 1", pgConn(p.Socket(), "shop"))
	require.ErrorContains(t, err, `password authentication failed for user "siphon"`)
	_, err = pgx.Connect(context.Background(), pgConn(p.Socket(), "shop")+" sslmode=disable")
	require.ErrorContains(t, err, `password authentication failed for user "siphon"`)

	require.Eventually(t, func() bool { return strings.Contains(h.log.String(), "agent: login failed") }, 5*time.Second, 10*time.Millisecond)
	require.NotContains(t, h.log.String(), "not-the-password")
}

// Locking the agent ends a session, and the connections open through it.
func TestStack_LockEndsALiveConnection(t *testing.T) {
	h := stackAgent(t, newApprover(true))
	s, err := h.stackSession("pg-src", stackServers[2].target)
	require.NoError(t, err)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, pgConn(s.Socket(), "shop")+" sslmode=disable")
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	var one int
	require.NoError(t, conn.QueryRow(ctx, "SELECT 1").Scan(&one))

	require.NoError(t, h.client.Lock(ctx))
	<-s.Done()
	require.Equal(t, agent.CodeLocked, code(t, s.Err()))
	require.Error(t, conn.QueryRow(ctx, "SELECT 1").Scan(&one))
	_, err = os.Stat(s.Socket())
	require.True(t, errors.Is(err, os.ErrNotExist))
}

// sshHopper reaches the stack's SSH hop with its own key, through
// golang.org/x/crypto/ssh: a stand-in for siphon's transport, which the
// agent is given the same way.
type sshHopper struct{}

func (sshHopper) Open(ctx context.Context, route engine.SSHRoute, far engine.Address) (engine.Hop, error) {
	state := os.Getenv("SIPHON_STACK_STATE")
	keyData, err := os.ReadFile(filepath.Join(state, "ssh", "id_ed25519"))
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(keyData)
	if err != nil {
		return nil, err
	}
	hostKeys, err := knownhosts.New(filepath.Join(state, "ssh", "known_hosts"))
	if err != nil {
		return nil, err
	}
	port := route.Port
	if port == 0 {
		port = 22
	}
	config := &ssh.ClientConfig{User: route.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: hostKeys, Timeout: 10 * time.Second}
	d := net.Dialer{Timeout: 10 * time.Second}
	addr := net.JoinHostPort(route.Host, strconv.Itoa(port))
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c, chans, reqs, err := ssh.NewClientConn(raw, addr, config)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return &sshHop{client: ssh.NewClient(c, chans, reqs), far: far}, nil
}

type sshHop struct {
	client *ssh.Client
	far    engine.Address
}

// Dial returns one end of a pipe copied to an SSH channel: a channel has no
// deadlines, and the drivers set them.
func (h *sshHop) Dial(ctx context.Context) (net.Conn, error) {
	ch, err := h.client.DialContext(ctx, "tcp", h.far.String())
	if err != nil {
		return nil, err
	}
	near, far := net.Pipe()
	go func() {
		done := make(chan struct{}, 2)
		go func() { _, _ = io.Copy(ch, far); done <- struct{}{} }()
		go func() { _, _ = io.Copy(far, ch); done <- struct{}{} }()
		<-done
		_ = ch.Close()
		_ = far.Close()
		<-done
	}()
	return near, nil
}

func (h *sshHop) ToolSocket(string) (string, error) { return "", errors.New("not used by the agent") }
func (h *sshHop) Diagnostic() string                { return "" }
func (h *sshHop) Close() error                      { return h.client.Close() }
