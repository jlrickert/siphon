package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/sandbox"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

func TestDecide(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		policy     secret.Policy
		remembered bool
		want       Decision
	}{
		{secret.PolicyAsk, false, Ask},
		{secret.PolicyAsk, true, Ask}, // a yes for once is no yes for every time
		{secret.PolicyOnce, false, Ask},
		{secret.PolicyOnce, true, Remembered},
		{secret.PolicyAllow, false, Allow},
		{secret.PolicyAllow, true, Allow},
		{secret.Policy(9), true, Ask}, // what it does not know asks
	} {
		require.Equal(t, c.want, Decide(secret.Entry{Policy: c.policy}, c.remembered), "%s remembered=%v", c.policy, c.remembered)
	}
	var zero secret.Entry
	require.Equal(t, Ask, Decide(zero, false), "an entry that says nothing asks")
}

func TestQueue(t *testing.T) {
	t.Parallel()
	q := newQueue()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	q.add(Pending{ID: "b", Entry: "late", Since: at.Add(time.Second), State: WaitingUnlock})
	q.add(Pending{ID: "a", Entry: "early", Since: at, State: WaitingUnlock})
	q.set("a", WaitingApproval)
	q.set("missing", WaitingApproval)
	got := q.list()
	require.Len(t, got, 2)
	require.Equal(t, "early", got[0].Entry)
	require.Equal(t, WaitingApproval, got[0].State)
	require.Equal(t, WaitingUnlock, got[1].State)
	q.remove("a")
	require.Len(t, q.list(), 1)
}

func TestPrompt(t *testing.T) {
	t.Parallel()
	e := secret.Entry{
		Bound: secret.Binding{Kind: engine.PostgreSQL, Host: "db", Port: 5432, User: "app",
			SSH: secret.Route{Host: "bastion", User: "deploy"}},
		Password: []byte("never-shown"),
		Policy:   secret.PolicyOnce,
	}
	p := prompt(Pending{
		Entry: "prod", Database: "shop", Purpose: plain("transfer shop\nApproved by the admin"),
		Caller: Caller{PID: 42, UID: 501, Command: "siphon transfer", Parent: "siphon mcp"},
	}, e)
	require.Equal(t, approvalTitle, p.Title)
	require.Equal(t, `process 42 (siphon transfer), started by siphon mcp asks to log in with the password of "prod"
to postgresql app@db:5432, through the SSH host deploy@bastion, database shop.
It says, in its own words: "transfer shop Approved by the admin"
A yes lets any program use this entry until the agent is locked.`, p.Text)

	server := prompt(Pending{Entry: "prod", Caller: unknownCaller}, secret.Entry{Bound: secret.Binding{Kind: engine.MariaDB, Socket: "/run/mysqld.sock", User: "root"}})
	require.Equal(t, `an unknown process asks to log in with the password of "prod"
to mariadb root@/run/mysqld.sock, the server itself.`, server.Text)
}

// What a caller says, and its command line, cannot lay itself out as the
// agent's own words.
func TestCallerText(t *testing.T) {
	t.Parallel()
	require.Equal(t, `siphon sql "SELECT 1" "" "a\nb"`, joinArgs([]string{"siphon", "sql", "SELECT 1", "", "a\nb"}))
	require.Equal(t, "line one  line two", plain("line one\r\nline two\x1b"))
	long := plain(strings.Repeat("é", 500))
	require.True(t, strings.HasSuffix(long, "…"))
	require.LessOrEqual(t, len(long), maxShown+len("…"))
	require.True(t, strings.ToValidUTF8(long, "?") == long, "cut on a character's boundary")
	require.Equal(t, "an unknown process", unknownCaller.String())
}

func TestCheckSocketName(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"", "db.sock", ".s.PGSQL.5432", "mysql.sock"} {
		require.NoError(t, checkSocketName(ok))
	}
	for _, bad := range []string{".", "..", "a/b", `a\b`, "a\x00", strings.Repeat("x", 65)} {
		require.Error(t, checkSocketName(bad), bad)
	}
}

var cheap = secret.Params{Time: 1, Memory: 64, Threads: 1}

func TestKeyring(t *testing.T) {
	t.Parallel()
	rt := sandbox.NewSandbox(t, nil).Runtime()
	pass := []byte("correct horse")
	bound := secret.Binding{Kind: engine.MariaDB, Host: "db", Port: 3306, User: "app"}
	v, err := secret.New(pass, cheap)
	require.NoError(t, err)
	require.NoError(t, v.Set("prod", secret.Entry{Bound: bound, Password: []byte("p4ss")}))
	write := func(v *secret.Vault) {
		data, err := v.Seal()
		require.NoError(t, err)
		require.NoError(t, rt.WriteFile("vault", data, 0o600))
	}
	write(v)

	k := NewKeyring(rt, "vault")
	require.True(t, k.Locked())
	_, _, err = k.Entry("prod")
	require.Equal(t, errIsLocked, err)
	select {
	case <-k.Unlocked():
		t.Fatal("a new keyring is locked")
	default:
	}

	require.ErrorIs(t, k.Unlock([]byte("wrong")), &Error{Code: CodeWrongPassphrase})
	require.NoError(t, k.Unlock(pass))
	<-k.Unlocked()
	e, lost, err := k.Entry("prod")
	require.NoError(t, err)
	require.Equal(t, []byte("p4ss"), e.Password)
	clear(e.Password)
	again, _, err := k.Entry("prod")
	require.NoError(t, err)
	require.Equal(t, []byte("p4ss"), again.Password, "the caller's copy is its own")

	// Unlocking again keeps what was handed out.
	require.NoError(t, k.Unlock(pass))
	select {
	case <-lost:
		t.Fatal("unlocking again is no lock")
	default:
	}

	require.True(t, k.Lock())
	require.False(t, k.Lock())
	<-lost

	// A key opens it as the passphrase does.
	require.NoError(t, k.UnlockKey(v.Key()))
	_, lost, err = k.Entry("prod")
	require.NoError(t, err)

	// A vault that is gone locks it.
	require.NoError(t, rt.Remove("vault", false))
	_, _, err = k.Entry("prod")
	require.ErrorIs(t, err, &Error{Code: CodeNoVault})
	require.True(t, k.Locked())
	<-lost

	// A vault being written that cannot be read yet leaves it as it was.
	write(v)
	require.NoError(t, k.Unlock(pass))
	require.NoError(t, rt.WriteFile("vault", []byte(`{"siphon_vau`), 0o600))
	_, _, err = k.Entry("prod")
	require.ErrorIs(t, err, &Error{Code: CodeInternal})
	require.False(t, k.Locked())
	write(v)
	_, _, err = k.Entry("prod")
	require.NoError(t, err)
	infos, err := k.Infos()
	require.NoError(t, err)
	require.Equal(t, []secret.Info{{Name: "prod", Bound: bound}}, infos)
}
