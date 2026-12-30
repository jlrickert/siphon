//go:build integration

package login_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jlrickert/siphon/internal/stacktest"
	"github.com/jlrickert/siphon/login"
	"github.com/stretchr/testify/require"
)

// These tests only read the stack's shop; the users some of them make are
// their own.
const (
	stackUser     = stacktest.User
	stackPassword = stacktest.Password
)

type stackServer struct{ name, version string }

var (
	mariaServers = []stackServer{{"maria-src", "13.1"}, {"maria-dst", "11.8"}}
	pgServers    = []stackServer{{"pg-src", "19"}, {"pg-dst", "18"}}
)

// serve starts a proxy to address on a unix socket and returns the socket's
// path. Errors of connections that were not logged in are collected.
func serve(t *testing.T, handshake login.Handshake, address, socketName, user, password, database string, sets ...func(*login.Server)) (socket string, failures func() []string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "login-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket = filepath.Join(dir, socketName)
	ln, err := net.Listen("unix", socket)
	require.NoError(t, err)

	dial := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
	errs := make(chan string, 64)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s := login.Server{Dial: dial, User: user, Password: []byte(password), Database: database}
		for _, set := range sets {
			set(&s)
		}
		login.Serve(ctx, ln, handshake, s, func(err error) { errs <- err.Error() })
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return socket, func() []string {
		var out []string
		for {
			select {
			case e := <-errs:
				out = append(out, e)
			default:
				return out
			}
		}
	}
}

// failed waits until at least n failures are collected and returns them.
// A connection's failure is told to the proxy's onError after the client
// was told, so it may not be there yet when the client's tool has exited.
func failed(t *testing.T, failures func() []string, n int) []string {
	t.Helper()
	var got []string
	require.Eventually(t, func() bool {
		got = append(got, failures()...)
		return len(got) >= n
	}, 10*time.Second, 10*time.Millisecond, "waiting for %d failure(s)", n)
	return got
}

// tool runs a client tool with an environment that holds no password, and
// returns its standard output.
func tool(t *testing.T, env []string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent"}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// without drops the lines of a dump that differ between two runs of the same
// dump: the host it names, and pg_dump's random restrict token.
func without(dump string) string {
	var kept []string
	for _, line := range strings.Split(dump, "\n") {
		if strings.HasPrefix(line, "-- Host:") || strings.HasPrefix(line, `\restrict`) || strings.HasPrefix(line, `\unrestrict`) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func mariadb(socket string, args ...string) []string {
	return append([]string{"--no-defaults", "--skip-ssl", "--socket=" + socket, "--user=whoever"}, args...)
}

func TestMariaDB_ClientsLogInWithoutAPassword(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, stackPassword, "shop")

			// The client: any user name, no password.
			out, err := tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SELECT CURRENT_USER(), DATABASE(), VERSION()", "shop")...)
			require.NoError(t, err)
			require.Contains(t, out, "siphon@%\tshop\t"+server.version)

			// A client that sends a password of its own, and names no
			// database, changes nothing: the session's database is used.
			out, err = tool(t, nil, "mariadb", mariadb(socket, "--password=not-it", "-N", "-e", "SELECT CURRENT_USER(), DATABASE()")...)
			require.NoError(t, err)
			require.Contains(t, out, "siphon@%\tshop")

			// One that names another database gets the session's.
			out, err = tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SELECT DATABASE()", "mysql")...)
			require.NoError(t, err)
			require.Equal(t, "shop\n", out)

			// A large result.
			out, err = tool(t, nil, "mariadb", mariadb(socket, "--max-allowed-packet=64M", "-N", "-e",
				"SELECT LENGTH(REPEAT('x', 10000000)), REPEAT('y', 10000000)")...)
			require.NoError(t, err)
			require.Len(t, out, len("10000000\t")+10_000_000+1)

			// The Go driver.
			db, err := sql.Open("mysql", "whoever@unix("+socket+")/shop")
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			// With arguments, so the statement is prepared and its rows come
			// in the binary form.
			var user string
			var sum int
			require.NoError(t, db.QueryRow("SELECT CURRENT_USER(), ? + ?", 20, 22).Scan(&user, &sum))
			require.Equal(t, "siphon@%", user)
			require.Equal(t, 42, sum)

			require.Empty(t, failures())
		})
	}
}

// The stack's MariaDB servers offer TLS, so the proxy logs in over it, and
// the server says its side of the session is encrypted. The client's socket
// is not.
func TestMariaDB_TheServerIsSpokenToOverTLS(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, stackPassword, "shop")
			out, err := tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SHOW SESSION STATUS LIKE 'Ssl_cipher'", "shop")...)
			require.NoError(t, err)
			name, cipher, _ := strings.Cut(strings.TrimSpace(out), "\t")
			require.Equal(t, "Ssl_cipher", name)
			require.NotEmpty(t, cipher, "the server's side of the session is TLS")
			require.Empty(t, failures())
		})
	}
}

// With Compress the servers say the session is compressed, under TLS or
// not, and everything a client does comes out the same.
func TestMariaDB_Compressed(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		for name, plain := range map[string]bool{"tls": false, "plain": true} {
			t.Run(server.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, stackPassword, "shop",
					func(s *login.Server) { s.Compress, s.Plain = true, plain })
				out, err := tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SHOW SESSION STATUS LIKE 'Compression'", "shop")...)
				require.NoError(t, err)
				require.Equal(t, "Compression\tON\n", out)

				// Replies and commands of more than a packet, or a frame.
				out, err = tool(t, nil, "mariadb", mariadb(socket, "--max-allowed-packet=64M", "-N", "-e",
					"SELECT REPEAT('y', 10000000); SELECT 1; SELECT SEQ, MD5(SEQ) FROM seq_1_to_50000; SELECT 2")...)
				require.NoError(t, err)
				require.True(t, strings.HasSuffix(out, "\n2\n"))
				require.Equal(t, 50003, strings.Count(out, "\n"))

				// A file loaded by the client is hundreds of packets with no
				// reply in between.
				file := filepath.Join(t.TempDir(), "rows")
				var rows strings.Builder
				for i := range 400_000 {
					fmt.Fprintf(&rows, "%d\tsome words for row %d\n", i, i)
				}
				require.NoError(t, os.WriteFile(file, []byte(rows.String()), 0o600))
				out, err = tool(t, nil, "mariadb", mariadb(socket, "--local-infile=1", "-N", "-e",
					"CREATE TEMPORARY TABLE r (id INT, t TEXT); LOAD DATA LOCAL INFILE '"+file+"' INTO TABLE r; SELECT COUNT(*), SUM(id) FROM r")...)
				require.NoError(t, err)
				require.Equal(t, "400000\t79999800000\n", out)

				// Prepared statements, whose close has no reply.
				db, err := sql.Open("mysql", "whoever@unix("+socket+")/shop")
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				db.SetMaxOpenConns(1)
				long := strings.Repeat("z", 3_000_000)
				for i := range 20 {
					var sum, size int
					require.NoError(t, db.QueryRow("SELECT ? + 1, LENGTH(?)", i, long).Scan(&sum, &size))
					require.Equal(t, i+1, sum)
					require.Equal(t, len(long), size)
				}
				require.Empty(t, failures())
			})
		}
	}
}

// A session for the server names no database.
func TestMariaDB_ServerSession(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, stackPassword, "")
			out, err := tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SELECT IFNULL(DATABASE(), 'none')", "shop")...)
			require.NoError(t, err)
			require.Equal(t, "none\n", out)
			require.Empty(t, failures())
		})
	}
}

func TestMariaDB_ADumpThroughTheProxyIsTheSameDump(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, stackPassword, "shop")

			args := []string{"--no-defaults", "--skip-dump-date", "--single-transaction", "--routines", "--triggers", "--events"}
			direct, err := tool(t, []string{"MYSQL_PWD=" + stackPassword}, "mariadb-dump",
				append(args, "--skip-ssl", "--host="+server.name, "--user="+stackUser, "shop")...)
			require.NoError(t, err)
			proxied, err := tool(t, nil, "mariadb-dump", append(args, "--skip-ssl", "--socket="+socket, "--user=whoever", "shop")...)
			require.NoError(t, err)

			if strings.HasSuffix(server.name, "-src") {
				require.Contains(t, direct, "INSERT INTO `orders`", "the seed is loaded (mise run seed)")
			}
			require.Equal(t, without(direct), without(proxied))
			require.Empty(t, failures())
		})
	}
}

// mariaRoot is a root connection to server, for making a test's own users.
func mariaRoot(t *testing.T, server string) *sql.DB {
	t.Helper()
	root, err := sql.Open("mysql", "root:rootpass@tcp("+server+":3306)/")
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func TestMariaDB_Ed25519(t *testing.T) {
	t.Parallel()
	const user = "login_ed25519"
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			root := mariaRoot(t, server.name)
			_, _ = root.Exec("INSTALL SONAME 'auth_ed25519'") // an error when it is installed already
			_, err := root.Exec("CREATE OR REPLACE USER " + user + "@'%' IDENTIFIED VIA ed25519 USING PASSWORD('ed-secret')")
			require.NoError(t, err)
			t.Cleanup(func() { _, _ = root.Exec("DROP USER IF EXISTS " + user + "@'%'") })
			_, err = root.Exec("GRANT SELECT ON shop.* TO " + user + "@'%'")
			require.NoError(t, err)

			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", user, "ed-secret", "shop")
			out, err := tool(t, nil, "mariadb", mariadb(socket, "-N", "-e", "SELECT CURRENT_USER()", "shop")...)
			require.NoError(t, err)
			require.Contains(t, out, user+"@%")
			require.Empty(t, failures())

			// And the wrong password for it is the server's refusal.
			socket, _ = serve(t, login.MariaDB, server.name+":3306", "mysql.sock", user, "wrong", "shop")
			_, err = tool(t, nil, "mariadb", mariadb(socket, "-e", "SELECT 1")...)
			require.ErrorContains(t, err, "Access denied for user '"+user+"'")
		})
	}
}

func TestMariaDB_AWrongPasswordIsTheServersRefusal(t *testing.T) {
	t.Parallel()
	for _, server := range mariaServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.MariaDB, server.name+":3306", "mysql.sock", stackUser, "wrong", "shop")

			_, err := tool(t, nil, "mariadb", mariadb(socket, "-e", "SELECT 1")...)
			require.ErrorContains(t, err, "Access denied for user 'siphon'")
			require.NotContains(t, err.Error(), "wrong")
			require.Len(t, failed(t, failures, 1), 1)

			// The Go driver gets the same refusal.
			db, err := sql.Open("mysql", "whoever@unix("+socket+")/shop")
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			require.ErrorContains(t, db.Ping(), "Access denied for user 'siphon'")
		})
	}
}

func pgTarget(socket, database string) string {
	return "host=" + filepath.Dir(socket) + " port=5432 user=whoever dbname=" + database
}

// The proxy speaks TLS to a PostgreSQL server exactly when the server has
// it, and the client's socket has none either way.
func TestPostgres_TLSWhenTheServerHasIt(t *testing.T) {
	t.Parallel()
	for _, server := range pgServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, stackPassword, "shop")
			out, err := tool(t, nil, "psql", "-X", "-At", "-c",
				"SELECT current_setting('ssl') = 'on', ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()", pgTarget(socket, "shop"))
			require.NoError(t, err)
			want := map[string]string{"pg-src": "t|t\n", "pg-dst": "f|f\n"}
			require.Equal(t, want[server.name], out, "whether the server has TLS, and whether the proxy used it")
			require.Empty(t, failures())
		})
	}
}

func TestPostgres_ClientsLogInWithoutAPassword(t *testing.T) {
	t.Parallel()
	for _, server := range pgServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, stackPassword, "shop")
			target := pgTarget(socket, "shop")

			out, err := tool(t, nil, "psql", "-X", "-At", "-c", "SELECT current_user, current_database(), current_setting('server_version_num')::int / 10000", target)
			require.NoError(t, err)
			require.Equal(t, "siphon|shop|"+server.version+"\n", out)

			// The newest protocol, which has longer cancel keys.
			out, err = tool(t, nil, "psql", "-X", "-At", "-c", "SELECT current_user", target+" max_protocol_version=latest")
			require.NoError(t, err)
			require.Equal(t, "siphon\n", out)

			// A large result.
			out, err = tool(t, nil, "psql", "-X", "-At", "-c", "SELECT repeat('y', 10000000)", target)
			require.NoError(t, err)
			require.Len(t, out, 10_000_001)

			// The Go driver, and a cancel, which arrives as a connection of
			// its own.
			ctx := context.Background()
			conn, err := pgx.Connect(ctx, target+" sslmode=disable")
			require.NoError(t, err)
			defer func() { _ = conn.Close(ctx) }()
			var user string
			require.NoError(t, conn.QueryRow(ctx, "SELECT current_user").Scan(&user))
			require.Equal(t, "siphon", user)

			// A cancel request names the server's process and key, which the
			// client got from the proxy, and must reach the server.
			started := time.Now()
			go func() {
				time.Sleep(300 * time.Millisecond)
				_ = conn.PgConn().CancelRequest(ctx)
			}()
			_, err = conn.Exec(ctx, "SELECT pg_sleep(30)")
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "%v", err)
			require.Equal(t, "57014", pgErr.Code, "query_canceled")
			require.Less(t, time.Since(started), 5*time.Second)

			// The connection is still good afterwards.
			require.NoError(t, conn.QueryRow(ctx, "SELECT current_user").Scan(&user))

			require.Empty(t, failures())
		})
	}
}

// Only the session's database may be named; a server session works in the
// postgres database.
func TestPostgres_OnlyTheSessionsDatabase(t *testing.T) {
	t.Parallel()
	for _, server := range pgServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, stackPassword, "shop")
			_, err := tool(t, nil, "psql", "-X", "-At", "-c", "SELECT 1", pgTarget(socket, "postgres"))
			require.ErrorContains(t, err, `this session is for the database "shop", not "postgres"`)
			require.Len(t, failed(t, failures, 1), 1)

			socket, failures = serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, stackPassword, "")
			out, err := tool(t, nil, "psql", "-X", "-At", "-c", "SELECT current_database()", pgTarget(socket, "postgres"))
			require.NoError(t, err)
			require.Equal(t, "postgres\n", out)
			_, err = tool(t, nil, "psql", "-X", "-At", "-c", "SELECT 1", pgTarget(socket, "shop"))
			require.ErrorContains(t, err, `this session is for the database "postgres"`)
			require.Len(t, failed(t, failures, 1), 1)
		})
	}
}

func TestPostgres_ADumpThroughTheProxyIsTheSameDump(t *testing.T) {
	t.Parallel()
	for _, server := range pgServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, stackPassword, "shop")

			direct, err := tool(t, []string{"PGPASSWORD=" + stackPassword}, "pg_dump", "host="+server.name+" user=siphon dbname=shop")
			require.NoError(t, err)
			proxied, err := tool(t, nil, "pg_dump", pgTarget(socket, "shop"))
			require.NoError(t, err)

			if strings.HasSuffix(server.name, "-src") {
				require.Contains(t, direct, "COPY public.orders", "the seed is loaded (mise run seed)")
			}
			require.Equal(t, without(direct), without(proxied))
			require.Empty(t, failures())
		})
	}
}

func TestPostgres_AWrongPasswordIsTheServersRefusal(t *testing.T) {
	t.Parallel()
	for _, server := range pgServers {
		t.Run(server.name, func(t *testing.T) {
			t.Parallel()
			socket, failures := serve(t, login.Postgres, server.name+":5432", ".s.PGSQL.5432", stackUser, "wrong", "shop")

			_, err := tool(t, nil, "psql", "-X", "-c", "SELECT 1", pgTarget(socket, "shop"))
			require.ErrorContains(t, err, `password authentication failed for user "siphon"`)
			require.NotContains(t, err.Error(), "wrong")
			require.Len(t, failed(t, failures, 1), 1)

			// The Go driver gets the same refusal, as the server's error.
			_, err = pgx.Connect(context.Background(), pgTarget(socket, "shop")+" sslmode=disable")
			var pgErr *pgconn.PgError
			require.True(t, errors.As(err, &pgErr), "%v", err)
			require.Equal(t, "28P01", pgErr.Code)
		})
	}
}
