//go:build integration

package mariadb_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/internal/conformance"
	"github.com/jlrickert/siphon/login"
	"github.com/jlrickert/siphon/transport"
	"github.com/stretchr/testify/require"
)

// The other ways to a server: through the SSH host remote, where the
// tools get a socket of the hop's, and through a session that is already
// logged in, as the agent serves one, where they get no password and no
// TLS.

// sshRoute is the route to remote, with the stack's own ssh config.
func sshRoute(t *testing.T, client engine.SSHClient) engine.SSHRoute {
	t.Helper()
	state := os.Getenv("SIPHON_STACK_STATE")
	if state == "" {
		t.Skip("SIPHON_STACK_STATE is not set: run in the stack's tools container")
	}
	return engine.SSHRoute{Host: "siphon-remote", ConfigFile: filepath.Join(state, "ssh", "config"), Client: client}
}

func TestTransfer_ThroughSSH(t *testing.T) {
	t.Parallel()
	for _, carrier := range []engine.SSHClient{engine.SSHProgram, engine.SSHBuiltin} {
		t.Run(string(carrier), func(t *testing.T) {
			t.Parallel()
			route := sshRoute(t, carrier)
			root, err := os.MkdirTemp("/tmp", "maria-")
			require.NoError(t, err)
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			hop, err := transport.New(newRuntime(t), transport.Options{TempDir: root}).
				Open(testContext(t), route, engine.Address{Host: "localhost", Port: 3306})
			require.NoError(t, err)
			t.Cleanup(func() { _ = hop.Close() })
			remote := server{host: "localhost", dial: hop.Dial}

			client := newClient(t)
			srcDB := srcServer.database(t, "src", "shop")
			hopDB := remote.database(t, "hop")
			dstDB := dstServer.database(t, "dst")
			behind := target("remote", hopDB)
			behind.Address = engine.Address{Host: "localhost"}
			behind.Via = route

			// Into the database behind the SSH host, then back out of it.
			result, err := transfer(t, client, siphon.TransferRequest{From: target(source, srcDB),
				To: siphon.ToDatabase{Target: behind}, Jobs: 4, Read: engine.PerTable{ChunkRows: 300}})
			requireDone(t, result, err)
			result, err = transfer(t, client, siphon.TransferRequest{From: behind,
				To: siphon.ToDatabase{Target: target(destination, dstDB)}, Jobs: 4})
			requireDone(t, result, err)
			require.Equal(t, checksums(t, srcServer.root(t), srcDB, shopTables...), checksums(t, dstServer.root(t), dstDB, shopTables...))

			ping, err := client.Ping(testContext(t), behind)
			require.NoError(t, err)
			require.Equal(t, "siphon-remote", ping.Via)
		})
	}
}

// sessions is a connector that serves every link as the agent does: a
// unix socket whose connections login has already logged in, for one
// database, with any user and no password.
type sessions struct{ t *testing.T }

func (c sessions) Connect(_ context.Context, tg engine.Target, need engine.Need) (engine.Link, error) {
	dir, err := os.MkdirTemp("/tmp", "maria-session-")
	if err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	address := net.JoinHostPort(tg.Address.Host, strconv.Itoa(tg.Address.Port))
	password := tg.Credential.(engine.Password).Value
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		login.Serve(ctx, ln, login.MariaDB, login.Server{
			Dial: func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", address)
			},
			User: tg.User, Password: []byte(password), Database: need.Database,
		}, nil)
	}()
	who := engine.Login{User: "whoever", Preauthenticated: true}
	l := &sessionLink{socket: socket, login: who, close: func() {
		cancel()
		<-done
		_ = os.RemoveAll(dir)
	}}
	if need.Tools {
		l.tools = engine.ToolAccess{Socket: socket, Database: need.Database, Login: who, Tools: tg.Tools}
	}
	return l, nil
}

type sessionLink struct {
	socket string
	login  engine.Login
	tools  engine.ToolAccess
	close  func()
	once   sync.Once
}

func (l *sessionLink) Dial(ctx context.Context) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", l.socket)
}
func (l *sessionLink) Login() engine.Login      { return l.login }
func (l *sessionLink) Tools() engine.ToolAccess { return l.tools }
func (l *sessionLink) Diagnostic() string       { return "" }
func (l *sessionLink) Close() error {
	l.once.Do(l.close)
	return nil
}

func TestTransfer_ThroughSessions(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	client, err := siphon.New(siphon.Options{Runtime: rt, Engines: []engine.Engine{mariadb.New()}, Connector: sessions{t}})
	require.NoError(t, err)
	srcDB := srcServer.database(t, "src", "shop", "objects")
	dstDB := dstServer.database(t, "dst")
	newDB := conformance.Name(t, "new")
	dstServer.grant(t, newDB)
	src, dst := target(source, srcDB), target(destination, dstDB)

	result, err := transfer(t, client, siphon.TransferRequest{From: src, To: siphon.ToDatabase{Target: dst}, Jobs: 4,
		Read: engine.PerTable{ChunkRows: 300}})
	requireDone(t, result, err)
	require.Equal(t, checksums(t, srcServer.root(t), srcDB, shopTables...), checksums(t, dstServer.root(t), dstDB, shopTables...))
	// Whoever logs in through the session is the session's user.
	require.Zero(t, definersNotSiphon(t, dstServer.root(t), dstDB))

	// A database made through a session on the server.
	result, err = transfer(t, client, siphon.TransferRequest{From: src,
		To: siphon.ToDatabase{Target: target(destination, newDB), CreateDatabase: true}, Read: engine.Snapshot{}})
	requireDone(t, result, err)
	require.Equal(t, checksums(t, srcServer.root(t), srcDB, shopTables...), checksums(t, dstServer.root(t), newDB, shopTables...))

	got, err := client.Query(testContext(t), siphon.QueryRequest{On: dst, SQL: "SELECT CURRENT_USER(), DATABASE()", ReadOnly: true})
	require.NoError(t, err)
	require.Equal(t, []string{"siphon@%", dstDB}, got.Rows[0])
	inspection, err := client.Inspect(testContext(t), target(destination, ""))
	require.NoError(t, err)
	require.NotEmpty(t, inspection.Databases)
}
