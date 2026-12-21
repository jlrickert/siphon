package mcp_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/fakeengine"
	"github.com/jlrickert/siphon/mcp"
	"github.com/jlrickert/siphon/ops"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

var (
	reads  = mcp.Options{Version: "1.2.3"}
	writes = mcp.Options{Version: "1.2.3", AllowWrites: true}
)

func TestTools(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for _, opts := range []mcp.Options{reads, writes} {
		session := h.client(opts, nil)
		init := session.InitializeResult()
		require.Equal(t, "siphon", init.ServerInfo.Name)
		require.Equal(t, "1.2.3", init.ServerInfo.Version)
		require.Contains(t, init.Instructions, "URLs are not accepted")

		list, err := session.ListTools(ctx(t), nil)
		require.NoError(t, err)
		byName := map[string]*sdk.Tool{}
		var names []string
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			byName[tool.Name] = tool
			require.NotEmpty(t, tool.Description, tool.Name)
			require.NotNil(t, tool.OutputSchema, "%s returns structured content", tool.Name)
			require.NotNil(t, tool.Annotations, tool.Name)
		}
		sort.Strings(names)
		require.Equal(t, []string{
			"backup_create", "backup_list", "backup_verify", "conn_test", "connections", "inspect", "query", "restore", "transfer",
		}, names)

		for _, name := range []string{"connections", "conn_test", "inspect", "backup_list", "backup_verify"} {
			require.True(t, byName[name].Annotations.ReadOnlyHint, name)
		}
		require.False(t, byName["backup_create"].Annotations.ReadOnlyHint)
		require.False(t, *byName["backup_create"].Annotations.DestructiveHint)
		for _, name := range []string{"query", "transfer", "restore"} {
			require.Equal(t, !opts.AllowWrites, byName[name].Annotations.ReadOnlyHint, name)
			require.Equal(t, opts.AllowWrites, *byName[name].Annotations.DestructiveHint, name)
		}

		// No tool takes a URL's ways in: an SSH host or a password variable.
		for _, tool := range list.Tools {
			properties := propertiesOf(t, tool.InputSchema)
			for key := range properties {
				require.NotContains(t, key, "ssh", tool.Name)
				require.NotContains(t, key, "password", tool.Name)
			}
		}
		query := propertiesOf(t, byName["query"].InputSchema)
		require.Contains(t, query, "write")
		require.NotContains(t, query, "read_only")
		// The descriptions are the requests' own.
		transfer := propertiesOf(t, byName["transfer"].InputSchema)
		require.Equal(t, "plan it and say what would be done, and do nothing", transfer["dry_run"].Description)
		require.Contains(t, transfer, "tables")
		require.Contains(t, transfer, "where")
	}
}

type property struct {
	Description string `json:"description"`
}

func propertiesOf(t *testing.T, schema any) map[string]property {
	t.Helper()
	raw, err := json.Marshal(schema)
	require.NoError(t, err)
	var s struct {
		Type                 string              `json:"type"`
		Properties           map[string]property `json:"properties"`
		AdditionalProperties any                 `json:"additionalProperties"`
	}
	require.NoError(t, json.Unmarshal(raw, &s))
	require.Equal(t, "object", s.Type)
	require.Equal(t, false, s.AdditionalProperties, "an input takes no key but its own")
	return s.Properties
}

func TestConnections_ShowNoAddress(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	session := h.client(reads, nil)

	r := call(t, session, "connections", nil)
	require.False(t, r.Failed, r.Text)
	var list mcp.Connections
	require.NoError(t, json.Unmarshal(r.Raw, &list))
	require.Equal(t, []mcp.Connection{
		{Name: "dev", Engine: engine.MariaDB},
		{Name: "dst", Engine: engine.MariaDB},
		{Name: "file", Engine: engine.SQLite},
		{Name: "hidden", Engine: engine.MariaDB},
		{Name: "ro", Engine: engine.MariaDB, Database: "shop", ReadOnly: true},
	}, list.Connections)
	for _, never := range []string{h.server.Address().Host, "app", "db.internal.example", "secretive_user", "bastion", "jumper", "data/app.db", password, "DST_PASSWORD"} {
		require.NotContains(t, r.Text, never)
	}
	var keys []map[string]any
	var raw struct {
		Connections []map[string]any `json:"connections"`
	}
	require.NoError(t, json.Unmarshal(r.Raw, &raw))
	keys = raw.Connections
	for _, c := range keys {
		for key := range c {
			require.Contains(t, []string{"name", "engine", "database", "readonly"}, key)
		}
	}
}

// The configuration is read again for every call.
func TestConfiguration_ReadEachCall(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	session := h.client(reads, nil)
	list := ok[mcp.Connections](t, session, "connections", nil)
	require.Len(t, list.Connections, 5)

	h.config(`  later:
    engine: sqlite
    path: later.db
`)
	list = ok[mcp.Connections](t, session, "connections", nil)
	require.Len(t, list.Connections, 6)

	// A configuration that does not load is the call's error.
	path := h.svc.Paths.UserConfig()
	require.NoError(t, h.rt.WriteFile(path, []byte("connections:\n  x:\n    nonsense: 1\n"), 0o600))
	fails(t, session, "connections", nil, ops.CodeConfig)
}

func TestConnTest(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	session := h.client(reads, nil)

	r := ok[ops.PingResult](t, session, "conn_test", map[string]any{"targets": []string{"dev:shop", "ro"}})
	require.Len(t, r.Connections, 2)
	for _, c := range r.Connections {
		require.True(t, c.OK)
		require.Equal(t, "fake 9.9", c.Version)
		require.Equal(t, engine.MariaDB, c.Engine)
	}
	// None is the default connection.
	r = ok[ops.PingResult](t, session, "conn_test", nil)
	require.Equal(t, "dev", r.Connections[0].Target)

	// What failed is in the result that comes with the error.
	env := fails(t, session, "conn_test", map[string]any{"targets": []string{"dev", "nosuch"}}, ops.CodeSomeFailed)
	require.Equal(t, ops.OpPing, env.Op)
	var partial ops.PingResult
	require.NoError(t, json.Unmarshal(env.Result, &partial))
	require.True(t, partial.Connections[0].OK)
	require.False(t, partial.Connections[1].OK)
	require.Equal(t, ops.CodeNoConnection, partial.Connections[1].Error.Code)
}

func TestNamesOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	session := h.client(writes, nil)
	url := fmt.Sprintf("mariadb://app@%s:%d/shop", h.server.Address().Host, h.server.Address().Port)

	fails(t, session, "inspect", map[string]any{"target": url}, ops.CodeNotAConnection)
	env := fails(t, session, "conn_test", map[string]any{"targets": []string{url}}, ops.CodeSomeFailed)
	var ping ops.PingResult
	require.NoError(t, json.Unmarshal(env.Result, &ping))
	require.Equal(t, ops.CodeNotAConnection, ping.Connections[0].Error.Code)
	fails(t, session, "query", map[string]any{"target": url, "sql": "SELECT 1"}, ops.CodeNotAConnection)
	fails(t, session, "transfer", map[string]any{"from": url, "to": "dst:copy", "dry_run": true}, ops.CodeNotAConnection)
	fails(t, session, "transfer", map[string]any{"from": "dev:shop", "to": url, "dry_run": true}, ops.CodeNotAConnection)
	fails(t, session, "backup_create", map[string]any{"from": url}, ops.CodeNotAConnection)
	fails(t, session, "restore", map[string]any{"from": "./nope", "to": url, "dry_run": true}, ops.CodeNotAConnection)

	// Ways in that only a URL needs are no input of any tool.
	for tool, arguments := range map[string]map[string]any{
		"inspect":       {"target": "dev", "ssh": "bastion"},
		"conn_test":     {"targets": []string{"dev"}, "password_env": "HOME"},
		"query":         {"target": "dev:shop", "sql": "SELECT 1", "ssh": "bastion"},
		"transfer":      {"from": "dev:shop", "to": "dst:copy", "from_ssh": "bastion", "dry_run": true},
		"backup_create": {"from": "dev:shop", "password_env": "HOME"},
		"restore":       {"from": "x", "to": "dst", "to_password_env": "HOME", "dry_run": true},
	} {
		text := refused(t, session, tool, arguments)
		require.Contains(t, text, "validating", tool)
	}
	// Nor is read_only, which write replaces.
	refused(t, session, "query", map[string]any{"target": "dev:shop", "sql": "SELECT 1", "read_only": false})
}

func TestInspect(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	session := h.client(reads, nil)

	r := ok[ops.InspectResult](t, session, "inspect", map[string]any{"target": "dev:shop"})
	require.Equal(t, "shop", r.Database)
	require.Len(t, r.Inventory.Tables, 4)

	r = ok[ops.InspectResult](t, session, "inspect", map[string]any{"target": "dev"})
	require.Len(t, r.Databases, 1)

	fails(t, session, "inspect", map[string]any{"target": "nosuch"}, ops.CodeNoConnection)
}

func TestQuery_ReadsOnlyUnlessAllowed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	reader := h.client(reads, nil)

	r := ok[ops.QueryResult](t, reader, "query", map[string]any{"target": "dev:shop", "sql": "SELECT COUNT(*) FROM customers"})
	require.True(t, r.ReadOnly)
	require.Equal(t, [][]string{{"50"}}, r.Rows)

	// Not allowed to write, a query cannot ask to.
	env := fails(t, reader, "query", map[string]any{"target": "dev:shop", "sql": "DELETE FROM customers", "write": true}, ops.CodeWritesNotAllowed)
	require.Contains(t, env.Error.Message, "--allow-writes")
	require.Equal(t, ops.OpQuery, env.Op)
	// And a statement that writes is refused, before anything connects.
	fails(t, reader, "query", map[string]any{"target": "dev:shop", "sql": "-- tidy\nDELETE FROM customers"}, ops.CodeReadOnly)
	require.Equal(t, 50, rowsOf(t, h.server, "shop", "customers"))

	// Allowed to write, a query still has to ask.
	writer := h.client(writes, nil)
	fails(t, writer, "query", map[string]any{"target": "dev:shop", "sql": "DELETE FROM customers"}, ops.CodeReadOnly)
	require.Equal(t, 50, rowsOf(t, h.server, "shop", "customers"))
	// A readonly connection stays so.
	fails(t, writer, "query", map[string]any{"target": "ro", "sql": "DELETE FROM customers", "write": true}, ops.CodeReadOnly)
	r = ok[ops.QueryResult](t, writer, "query", map[string]any{"target": "dev:shop", "sql": "DELETE FROM customers WHERE id > 10", "write": true})
	require.False(t, r.ReadOnly)
	require.Equal(t, int64(40), r.Affected)
	require.Equal(t, 10, rowsOf(t, h.server, "shop", "customers"))
}

func TestQuery_MaxRows(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	session := h.client(reads, nil)

	r := ok[ops.QueryResult](t, session, "query", map[string]any{"target": "dev:shop", "sql": "SELECT * FROM orders"})
	require.Len(t, r.Rows, mcp.DefaultMaxRows)
	require.True(t, r.Truncated)

	r = ok[ops.QueryResult](t, session, "query", map[string]any{"target": "dev:shop", "sql": "SELECT * FROM orders", "max_rows": 1000})
	require.Len(t, r.Rows, 400)
	require.False(t, r.Truncated)

	r = ok[ops.QueryResult](t, session, "query", map[string]any{"target": "dev:shop", "sql": "SELECT * FROM orders", "max_rows": 3})
	require.Len(t, r.Rows, 3)

	fails(t, session, "query", map[string]any{"target": "dev:shop", "sql": "SELECT 1", "max_rows": -1}, ops.CodeInvalid)
	// The schema says what is required.
	require.Contains(t, refused(t, session, "query", map[string]any{"target": "dev:shop"}), "sql")

	// And that 0 is the default, not every row, as ops' own description
	// has it.
	tools, err := session.ListTools(ctx(t), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		if tool.Name != "query" {
			continue
		}
		schema, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var input struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(schema, &input))
		description := input.Properties["max_rows"].Description
		require.Contains(t, description, fmt.Sprint(mcp.DefaultMaxRows))
		require.NotContains(t, description, "all")
	}
}

func TestTransfer_OnlyPlansUnlessAllowed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.NewDB())
	reader := h.client(reads, nil)

	env := fails(t, reader, "transfer", map[string]any{"from": "dev:shop", "to": "dst:copy"}, ops.CodeWritesNotAllowed)
	require.Contains(t, env.Error.Message, "dry_run")

	r := ok[ops.TransferResult](t, reader, "transfer", map[string]any{"from": "dev:shop", "to": "dst:copy", "dry_run": true})
	require.True(t, r.DryRun)
	require.NotEmpty(t, r.Plan)
	require.Empty(t, r.Steps)
	db, _ := h.server.Get("copy")
	require.True(t, db.IsEmpty(), "a dry run writes nothing")

	// A restore too.
	fails(t, reader, "restore", map[string]any{"from": "./nope", "to": "dst:copy"}, ops.CodeWritesNotAllowed)
	// The request's own checks come back as its errors.
	fails(t, reader, "transfer", map[string]any{"from": "dev:shop", "to": "dst:copy", "dry_run": true, "structure_only": true, "data_only": true}, ops.CodeInvalid)
	fails(t, reader, "transfer", map[string]any{"from": "dev:shop", "to": "dst:copy", "dry_run": true, "groups": []string{"nosuch"}}, ops.CodeNoGroup)
	fails(t, reader, "transfer", map[string]any{"profile": "nosuch", "dry_run": true}, ops.CodeNoProfile)
}

func TestTransfer_Runs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	var mu sync.Mutex
	var notes []*sdk.ProgressNotificationParams
	session := h.client(writes, func(p *sdk.ProgressNotificationParams) {
		mu.Lock()
		defer mu.Unlock()
		notes = append(notes, p)
	})

	r := ok[ops.TransferResult](t, session, "transfer", map[string]any{
		"from": "dev:shop", "to": "dst:copy", "create_database": true,
	}, "transfer-1")
	require.False(t, r.DryRun)
	require.Equal(t, "dev", r.From)
	require.Equal(t, "dst", r.To)
	require.NotEmpty(t, r.Steps)
	require.Empty(t, r.Failed())
	require.Positive(t, r.Bytes)
	require.Nil(t, r.Recovery)
	require.Equal(t, 400, rowsOf(t, h.server, "copy", "orders"))

	// Progress came from the steps: rising, against the plan's steps, and
	// all of them by the end.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(notes) > 0 && notes[len(notes)-1].Progress == float64(len(r.Plan))
	}, 10*time.Second, 10*time.Millisecond)
	mu.Lock()
	for i, n := range notes {
		require.Equal(t, "transfer-1", n.ProgressToken)
		require.Equal(t, float64(len(r.Plan)), n.Total)
		require.NotEmpty(t, n.Message)
		if i > 0 {
			require.Greater(t, n.Progress, notes[i-1].Progress, "progress rises with each notification")
		}
	}
	var messages []string
	for _, n := range notes {
		messages = append(messages, n.Message)
	}
	mu.Unlock()
	require.True(t, slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, "orders: started") }), "%q", messages)
	require.True(t, slices.ContainsFunc(messages, func(m string) bool { return strings.Contains(m, "orders: done") }), "%q", messages)

	// Again: what copy holds is backed up first.
	r = ok[ops.TransferResult](t, session, "transfer", map[string]any{
		"from": "dev:shop", "to": "dst:copy", "tables": []string{"orders"}, "where": map[string]string{"orders": "id <= 10"},
	})
	require.NotNil(t, r.Recovery)
	require.True(t, r.Recovery.Taken)
	require.Equal(t, "recovery-dst-copy-2026-12-21-10-30-15", filepath.Base(r.Recovery.Dir))
	require.Equal(t, 10, rowsOf(t, h.server, "copy", "orders"))

	// A call without a token is sent no progress.
	mu.Lock()
	before := len(notes)
	mu.Unlock()
	ok[ops.TransferResult](t, session, "transfer", map[string]any{"from": "dev:shop", "to": "dst:copy", "no_backup": true})
	mu.Lock()
	require.Len(t, notes, before)
	mu.Unlock()
}

func TestTransfer_Profile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config(`table_groups:
  sales:
    tables: [orders, order_items]
transfers:
  nightly:
    from: dev:shop
    to: dst:copy
    groups: [sales]
    data_only: true
`)
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.Shop())
	session := h.client(reads, nil)

	r := ok[ops.TransferResult](t, session, "transfer", map[string]any{"profile": "nightly", "dry_run": true})
	require.Equal(t, "dev", r.From)
	require.Equal(t, "dst", r.To)
	for _, s := range r.Plan {
		require.Contains(t, []string{"orders", "order_items"}, s.Covers.Table)
	}
	// What the call gives wins over the profile.
	r = ok[ops.TransferResult](t, session, "transfer", map[string]any{"profile": "nightly", "to": "dev:copy", "dry_run": true})
	require.Equal(t, "dev", r.To)
}

// A call that gives false or 0 gives it over what the profile says, as a
// flag does on the command line.
func TestTransfer_ProfileGivenFalse(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.config(`transfers:
  nightly:
    from: dev:shop
    to: dst:copy
    tables: [orders]
    data_only: true
`)
	h.server.Put("shop", fakeengine.Shop())
	h.server.Put("copy", fakeengine.Shop())
	session := h.client(reads, nil)

	phases := func(r ops.TransferResult) []engine.Phase {
		var out []engine.Phase
		for _, s := range r.Plan {
			out = append(out, s.Phase)
		}
		return out
	}
	const schema = engine.Phase("schema")
	r := ok[ops.TransferResult](t, session, "transfer", map[string]any{"profile": "nightly", "dry_run": true})
	require.NotContains(t, phases(r), schema, "the profile's data_only")

	r = ok[ops.TransferResult](t, session, "transfer", map[string]any{"profile": "nightly", "data_only": false, "dry_run": true})
	require.Contains(t, phases(r), schema, "data_only false wins over the profile")
}

func TestBackups(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	reader := h.client(reads, nil)

	// A backup is always allowed: it only makes a new directory.
	plan := ok[ops.BackupResult](t, reader, "backup_create", map[string]any{"from": "dev:shop", "dry_run": true})
	require.True(t, plan.DryRun)
	require.Nil(t, plan.Backup)
	b := ok[ops.BackupResult](t, reader, "backup_create", map[string]any{"from": "dev:shop"})
	require.NotNil(t, b.Backup)
	require.Equal(t, "dev-shop-2026-12-21-10-30-15", filepath.Base(b.Dir))
	require.Equal(t, 4, b.Backup.Tables)
	named := ok[ops.BackupResult](t, reader, "backup_create", map[string]any{"from": "dev:shop", "name": "some", "tables": []string{"orders"}})
	require.True(t, named.Backup.Partial)
	fails(t, reader, "backup_create", map[string]any{"from": "dev:shop", "name": "some"}, ops.CodeBackupExists)
	fails(t, reader, "backup_create", map[string]any{"from": "dev:shop", "name": "a/b"}, ops.CodeInvalid)
	fails(t, reader, "backup_create", map[string]any{"from": "dev:shop", "compress": "lzma"}, ops.CodeInvalid)

	list := ok[ops.BackupListResult](t, reader, "backup_list", nil)
	require.Len(t, list.Backups, 2)
	require.Equal(t, h.ops.Config().BackupRoot(nil), list.Dir)

	v := ok[ops.BackupVerifyResult](t, reader, "backup_verify", map[string]any{"backup": "some"})
	require.Equal(t, 1, v.Tables)
	fails(t, reader, "backup_verify", map[string]any{"backup": "nosuch"}, ops.CodeNoSuchBackup)
	fails(t, reader, "backup_verify", map[string]any{"backup": "./nope"}, ops.CodeNotBackup)

	// A restore is only planned by a server that only reads.
	fails(t, reader, "restore", map[string]any{"from": "some", "to": "dst:restored", "create_database": true}, ops.CodeWritesNotAllowed)
	p := ok[ops.RestoreResult](t, reader, "restore", map[string]any{"from": "some", "to": "dst:restored", "create_database": true, "dry_run": true})
	require.True(t, p.DryRun)
	require.NotEmpty(t, p.Plan)
	_, made := h.server.Get("restored")
	require.False(t, made)

	writer := h.client(writes, nil)
	r := ok[ops.RestoreResult](t, writer, "restore", map[string]any{"from": "some", "to": "dst:restored", "create_database": true})
	require.Empty(t, r.Failed())
	require.Equal(t, 400, rowsOf(t, h.server, "restored", "orders"))
	env := fails(t, writer, "restore", map[string]any{"from": filepath.Base(b.Dir), "to": "dst:restored"}, ops.CodeNotEmpty)
	require.Contains(t, env.Error.Message, "force")
	r = ok[ops.RestoreResult](t, writer, "restore", map[string]any{"from": filepath.Base(b.Dir), "to": "dst:restored", "force": true, "tables": []string{"customers"}})
	require.Empty(t, r.Failed())
}

// A connection whose password is in the vault is reached through the
// agent: the agent is told the tool call and the client, and its waits
// are progress.
func TestThroughTheAgent(t *testing.T) {
	t.Parallel()
	open, err := fakeengine.StartServer(fakeengine.ServerOptions{Version: "fake 9.9"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = open.Close() })
	open.Put("shop", fakeengine.Shop())
	until := testNow.Add(time.Minute)
	s := &sessions{server: open.Address(), dir: shortDir(t), waits: []agent.State{{For: "locked", Until: until}, {For: "asking", Until: until}}}
	h := newHarness(t, func(o *ops.Options) { o.Sessions = s })
	h.config(fmt.Sprintf(`  vaulted:
    engine: mariadb
    host: %s
    port: %d
    user: app
    secret: shop
`, open.Address().Host, open.Address().Port))

	var mu sync.Mutex
	var messages []string
	session := h.client(reads, func(p *sdk.ProgressNotificationParams) {
		mu.Lock()
		defer mu.Unlock()
		messages = append(messages, p.Message)
	})
	r := ok[ops.InspectResult](t, session, "inspect", map[string]any{"target": "vaulted:shop"}, 7)
	require.Len(t, r.Inventory.Tables, 4)

	asked := s.requests()
	require.Len(t, asked, 1)
	require.Equal(t, "shop", asked[0].Entry)
	require.Contains(t, asked[0].Purpose, `siphon mcp inspect {"target":"vaulted:shop"}`)
	require.Contains(t, asked[0].Purpose, `the MCP client "test-client 0.1", through siphon mcp`)
	for _, login := range open.Logins() {
		require.True(t, login.Preauthenticated)
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(messages) >= 3
	}, 10*time.Second, 10*time.Millisecond)
	mu.Lock()
	require.Contains(t, messages[0], "waiting for the agent to be unlocked")
	require.Contains(t, messages[1], "waiting for a person to approve the use of shop")
	require.Contains(t, messages[2], "the agent logged in with shop")
	mu.Unlock()

	s.waits = nil
	s.err = &agent.Error{Code: agent.CodeRefused, Message: "refused"}
	fails(t, session, "inspect", map[string]any{"target": "vaulted:shop"}, ops.CodeAgentRefused)
}

// Nothing a tool returns holds a password, given or failed.
func TestNoPasswordInAnyReply(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.server.Put("shop", fakeengine.Shop())
	session := h.client(writes, nil)
	for _, c := range []struct {
		tool      string
		arguments map[string]any
	}{
		{"connections", nil},
		{"conn_test", map[string]any{"targets": []string{"dev", "dst", "ro"}}},
		{"inspect", map[string]any{"target": "dev:shop"}},
		{"query", map[string]any{"target": "dev:shop", "sql": "SELECT * FROM customers"}},
		{"transfer", map[string]any{"from": "dev:shop", "to": "dst:copy", "create_database": true}},
		{"backup_create", map[string]any{"from": "dst:copy", "name": "copy"}},
		{"backup_list", nil},
		{"backup_verify", map[string]any{"backup": "copy"}},
		{"restore", map[string]any{"from": "copy", "to": "dst:again", "create_database": true}},
	} {
		tool, arguments := c.tool, c.arguments
		r := call(t, session, tool, arguments)
		require.False(t, r.Failed, "%s: %s", tool, r.Text)
		require.NotContains(t, r.Text, password, tool)
		require.NotContains(t, string(r.Raw), password, tool)
	}
}
