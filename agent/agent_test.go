package agent_test

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/stretchr/testify/require"
)

func TestClient_NotRunning(t *testing.T) {
	t.Parallel()
	client := agent.NewClient(filepath.Join(shortDir(t), "none.sock"))
	_, err := client.Status(context.Background())
	require.ErrorIs(t, err, agent.ErrNotRunning)
	_, err = client.Session(context.Background(), agent.SessionRequest{Entry: "dev", Target: devTarget}, nil)
	require.ErrorIs(t, err, agent.ErrNotRunning)
}

func TestAgent_UnlockAndStatus(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	ctx := context.Background()
	s, err := h.client.Status(ctx)
	require.NoError(t, err)
	require.True(t, s.Locked)
	require.Empty(t, s.Entries, "entries are listed only while unlocked")
	require.Equal(t, "vault", s.Vault)

	require.Equal(t, agent.CodeWrongPassphrase, code(t, h.client.Unlock(ctx, []byte("battery staple"))))
	h.unlock()
	s, err = h.client.Status(ctx)
	require.NoError(t, err)
	require.False(t, s.Locked)
	require.Equal(t, []agent.EntryInfo{
		{Name: "dev", Bound: bind(t, devTarget), Policy: secret.PolicyAllow},
		{Name: "once", Bound: bind(t, onceTarget), Policy: secret.PolicyOnce},
		{Name: "prod", Bound: bind(t, prodTarget), Policy: secret.PolicyAsk},
	}, s.Entries)

	require.NoError(t, h.client.Lock(ctx))
	s, err = h.client.Status(ctx)
	require.NoError(t, err)
	require.True(t, s.Locked)
	require.Contains(t, h.log.String(), "agent: unlocked")
	require.Contains(t, h.log.String(), "agent: locked")
}

func TestAgent_NoVault(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	require.NoError(t, h.rt.Remove("vault", false))
	require.Equal(t, agent.CodeNoVault, code(t, h.client.Unlock(context.Background(), passphrase)))
}

// An entry that needs no yes gets a session at once: a socket in a new
// private directory, which goes when the session is closed.
func TestSession_Allowed(t *testing.T) {
	t.Parallel()
	ask := newApprover(false)
	h := start(t, agent.Options{Approver: ask})
	h.unlock()

	var states []agent.State
	s, err := h.session("dev", devTarget, func(st agent.State) { states = append(states, st) })
	require.NoError(t, err)
	require.Empty(t, states, "what waits for nothing says nothing")
	require.Zero(t, ask.count(), "an entry that allows is not asked about")

	info, err := os.Stat(s.Socket())
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSocket)
	dir, err := os.Stat(filepath.Dir(s.Socket()))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), dir.Mode().Perm())

	st, err := h.client.Status(context.Background())
	require.NoError(t, err)
	require.Len(t, st.Sessions, 1)
	require.Equal(t, "dev", st.Sessions[0].Entry)
	require.Equal(t, os.Getpid(), st.Sessions[0].Caller.PID, "the caller is who the system says it is")

	require.NoError(t, s.Close())
	require.NoError(t, s.Err())
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Dir(s.Socket()))
		return errors.Is(err, os.ErrNotExist)
	}, 5*time.Second, 10*time.Millisecond, "the session's directory is removed")
	require.Eventually(t, func() bool {
		st, err := h.client.Status(context.Background())
		return err == nil && len(st.Sessions) == 0
	}, 5*time.Second, 10*time.Millisecond)

	st, err = h.client.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, agent.OutcomeAllowed, st.Recent[0].Outcome)
	require.Contains(t, h.log.String(), "agent: session ended")
}

// The socket gets the name the request asks for, which is how PostgreSQL's
// clients find it.
func TestSession_ToolSocketName(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	h.unlock()
	s, err := h.client.Session(context.Background(), agent.SessionRequest{
		Entry: "dev", Target: devTarget, Database: "shop", ToolSocket: ".s.PGSQL.5432",
	}, nil)
	require.NoError(t, err)
	defer func() { _ = s.Close() }()
	require.Equal(t, ".s.PGSQL.5432", filepath.Base(s.Socket()))
}

// The person is asked in the agent's words: the entry, the bound address
// and its SSH host, the database, the caller as the system knows it, and
// the purpose as the caller's own claim.
func TestSession_AskApproved(t *testing.T) {
	t.Parallel()
	ask := newApprover(true)
	h := start(t, agent.Options{Approver: ask, Hopper: &hopper{}})
	h.unlock()

	var states []agent.State
	s, err := h.session("prod", prodTarget, func(st agent.State) { states = append(states, st) })
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	require.Len(t, states, 1)
	require.Equal(t, agent.WaitingApproval, states[0].For)
	require.Equal(t, h.clock.Now().Add(time.Minute), states[0].Until)

	p := ask.last()
	require.Equal(t, "siphon: a database login is asked for", p.Title)
	for _, want := range []string{
		`"prod"`, "mariadb app@db.internal:3306", "through the SSH host deploy@bastion:22", "database shop",
		"process " + strconv.Itoa(os.Getpid()), `in its own words: "siphon transfer dev:shop prod:shop"`,
	} {
		require.Contains(t, p.Text, want)
	}
	require.NotContains(t, p.Text, prodPassword)
}

func TestSession_AskRefused(t *testing.T) {
	t.Parallel()
	ask := newApprover(false)
	h := start(t, agent.Options{Approver: ask, Hopper: &hopper{}})
	h.unlock()

	_, err := h.session("prod", prodTarget, nil)
	require.Equal(t, agent.CodeRefused, code(t, err))
	require.ErrorIs(t, err, &agent.Error{Code: agent.CodeRefused})

	// An approver that fails refuses too.
	ask.set(true, errors.New("the dialog broke"))
	_, err = h.session("prod", prodTarget, nil)
	require.Equal(t, agent.CodeRefused, code(t, err))

	st, err := h.client.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, agent.OutcomeRefused, st.Recent[0].Outcome)
	require.Empty(t, st.Sessions)
	require.Contains(t, h.log.String(), "outcome=refused")
}

func TestSession_NobodyToAsk(t *testing.T) {
	t.Parallel()
	for name, a := range map[string]broker.Approver{
		"none":        nil,
		"unavailable": broker.ApproverFunc(func(context.Context, broker.Prompt) (bool, error) { return false, broker.ErrUnavailable }),
		"default without a terminal on this system": nilIfDarwin(agent.DefaultApprover(nil, nil)),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := start(t, agent.Options{Approver: a, Hopper: &hopper{}})
			h.unlock()
			_, err := h.session("prod", prodTarget, nil)
			require.Equal(t, agent.CodeNobodyToAsk, code(t, err))
			// What needs no yes still goes.
			s, err := h.session("dev", devTarget, nil)
			require.NoError(t, err)
			require.NoError(t, s.Close())
		})
	}
}

// nilIfDarwin leaves the default approver out on a Mac, where it would
// show a real dialog.
func nilIfDarwin(a broker.Approver) broker.Approver {
	if isDarwin {
		return nil
	}
	return a
}

// An entry that asks once is asked about once per unlock.
func TestSession_AskOncePerUnlock(t *testing.T) {
	t.Parallel()
	ask := newApprover(true)
	h := start(t, agent.Options{Approver: ask})
	h.unlock()

	for range 3 {
		s, err := h.session("once", onceTarget, nil)
		require.NoError(t, err)
		require.NoError(t, s.Close())
	}
	require.Equal(t, 1, ask.count())
	require.Contains(t, ask.last().Text, "until the agent is locked")
	st, err := h.client.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, agent.OutcomeRemembered, st.Recent[0].Outcome)
	require.Equal(t, agent.OutcomeApproved, st.Recent[2].Outcome)

	// Locking forgets the yes.
	require.NoError(t, h.client.Lock(context.Background()))
	h.unlock()
	s, err := h.session("once", onceTarget, nil)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.Equal(t, 2, ask.count())

	// A no is not remembered.
	ask.set(false, nil)
	require.NoError(t, h.client.Lock(context.Background()))
	h.unlock()
	_, err = h.session("once", onceTarget, nil)
	require.Error(t, err)
	_, err = h.session("once", onceTarget, nil)
	require.Error(t, err)
	require.Equal(t, 4, ask.count())
}

// A target that is not the entry's address is refused, with how to bind
// the entry again, and nobody is asked.
func TestSession_NotBound(t *testing.T) {
	t.Parallel()
	ask := newApprover(true)
	h := start(t, agent.Options{Approver: ask, Hopper: &hopper{}})
	h.unlock()

	for name, change := range map[string]func(*engine.Target){
		"another host":     func(t *engine.Target) { t.Address.Host = "evil.example" },
		"another user":     func(t *engine.Target) { t.User = "root" },
		"another SSH host": func(t *engine.Target) { t.Via.Host = "elsewhere" },
		"no SSH host":      func(t *engine.Target) { t.Via = engine.SSHRoute{} },
		"another engine":   func(t *engine.Target) { t.Kind = engine.PostgreSQL },
	} {
		t.Run(name, func(t *testing.T) {
			target := prodTarget
			change(&target)
			_, err := h.session("prod", target, nil)
			require.Equal(t, agent.CodeNotBound, code(t, err))
			require.ErrorContains(t, err, "the entry prod is bound to mariadb app@db.internal:3306 through SSH deploy@bastion:22")
			require.ErrorContains(t, err, "siphon secret set prod --for prod")
		})
	}
	require.Zero(t, ask.count())
}

func TestSession_BadRequests(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	h.unlock()
	noPort := devTarget
	noPort.Address.Port = 0
	for name, req := range map[string]agent.SessionRequest{
		"entry name":  {Entry: "has space", Target: devTarget},
		"no engine":   {Entry: "dev", Target: engine.Target{Address: devTarget.Address, User: "dev"}},
		"a file":      {Entry: "dev", Target: engine.Target{Kind: engine.SQLite, Address: engine.Address{Path: "/x.db"}}},
		"no port":     {Entry: "dev", Target: noPort},
		"socket name": {Entry: "dev", Target: devTarget, ToolSocket: "../escape"},
		"database":    {Entry: "dev", Target: devTarget, Database: "a\x00b"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := h.client.Session(context.Background(), req, nil)
			require.Equal(t, agent.CodeBadRequest, code(t, err))
		})
	}
	_, err := h.session("nope", devTarget, nil)
	require.Equal(t, agent.CodeNoEntry, code(t, err))
	require.ErrorContains(t, err, "siphon secret set nope --for CONNECTION")
}

// A request to a locked agent waits for it to be unlocked, and says so.
func TestSession_WaitsToBeUnlocked(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	states := make(chan agent.State, 4)
	got := make(chan error, 1)
	go func() {
		s, err := h.session("dev", devTarget, func(st agent.State) { states <- st })
		if err == nil {
			_ = s.Close()
		}
		got <- err
	}()
	st := <-states
	require.Equal(t, agent.WaitingUnlock, st.For)
	status, err := h.client.Status(context.Background())
	require.NoError(t, err)
	require.Len(t, status.Pending, 1)
	require.Equal(t, agent.WaitingUnlock, status.Pending[0].State)
	require.Equal(t, "dev", status.Pending[0].Entry)

	h.unlock()
	require.NoError(t, <-got)
	status, err = h.client.Status(context.Background())
	require.NoError(t, err)
	require.Empty(t, status.Pending)
}

// No answer is a no: a request gives up when its wait is over, by the
// agent's clock.
func TestSession_Timeout(t *testing.T) {
	t.Parallel()
	t.Run("locked", func(t *testing.T) {
		t.Parallel()
		h := start(t, agent.Options{Wait: 30 * time.Second})
		got := make(chan error, 1)
		waiting := make(chan struct{}, 1)
		go func() {
			_, err := h.session("dev", devTarget, func(agent.State) { waiting <- struct{}{} })
			got <- err
		}()
		<-waiting
		h.clock.Advance(31 * time.Second)
		err := <-got
		require.Equal(t, agent.CodeTimeout, code(t, err))
		require.ErrorContains(t, err, "not unlocked within 30s")
	})
	t.Run("not answered", func(t *testing.T) {
		t.Parallel()
		ask := newApprover(true)
		ask.block = true
		h := start(t, agent.Options{Approver: ask, Hopper: &hopper{}, Wait: 30 * time.Second})
		h.unlock()
		got := make(chan error, 1)
		go func() {
			_, err := h.session("prod", prodTarget, nil)
			got <- err
		}()
		<-ask.asked
		h.clock.Advance(31 * time.Second)
		err := <-got
		require.Equal(t, agent.CodeTimeout, code(t, err))
		st, err := h.client.Status(context.Background())
		require.NoError(t, err)
		require.Equal(t, agent.OutcomeNotAnswered, st.Recent[0].Outcome)
	})
}

// Locking while a person is asked refuses the request.
func TestSession_LockedWhileAsking(t *testing.T) {
	t.Parallel()
	ask := newApprover(true)
	ask.block = true
	h := start(t, agent.Options{Approver: ask, Hopper: &hopper{}})
	h.unlock()
	got := make(chan error, 1)
	go func() {
		_, err := h.session("prod", prodTarget, nil)
		got <- err
	}()
	<-ask.asked
	require.NoError(t, h.client.Lock(context.Background()))
	require.Equal(t, agent.CodeLocked, code(t, <-got))
}

// holdingServer accepts connections and never answers, like a database
// that is slow to greet; it reports each connection.
func holdingServer(t *testing.T) (engine.Address, <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conns := make(chan net.Conn, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
			conns <- c
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return engine.Address{Host: "127.0.0.1", Port: addr.Port}, conns
}

// Locking ends every session: its socket goes, the connections through it
// are closed, and the caller is told why.
func TestLock_EndsSessions(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	addr, conns := holdingServer(t)
	target := engine.Target{Name: "held", Kind: engine.MariaDB, Address: addr, User: "app"}
	writeVault(t, h.rt, passphrase, map[string]secret.Entry{
		"held": {Bound: bind(t, target), Password: []byte(devPassword), Policy: secret.PolicyAllow},
	})
	h.unlock()

	s, err := h.session("held", target, nil)
	require.NoError(t, err)
	client, err := net.Dial("unix", s.Socket())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	server := <-conns // the agent dialed the bound address for it

	require.NoError(t, h.client.Lock(context.Background()))
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	require.Equal(t, agent.CodeLocked, code(t, s.Err()))

	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = client.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the client's connection is closed")
	_ = server.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = server.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the server's connection is closed")
	_, err = os.Stat(s.Socket())
	require.ErrorIs(t, err, os.ErrNotExist)
}

// siphon secret set writes the vault under the same passphrase, and the
// agent reads it again; a vault under another passphrase locks the agent
// and ends its sessions.
func TestAgent_ReadsTheVaultAgain(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	h.unlock()
	s, err := h.session("dev", devTarget, nil)
	require.NoError(t, err)

	data, err := h.rt.ReadFile("vault")
	require.NoError(t, err)
	v, err := secret.Open(data, passphrase)
	require.NoError(t, err)
	other := engine.Target{Name: "test", Kind: engine.PostgreSQL, Address: engine.Address{Host: "127.0.0.1", Port: 5433}, User: "t"}
	require.NoError(t, v.Set("test", secret.Entry{Bound: bind(t, other), Password: []byte("testpass"), Policy: secret.PolicyAllow}))
	sealed, err := v.Seal()
	require.NoError(t, err)
	require.NoError(t, h.rt.WriteFile("vault", sealed, 0o600))

	s2, err := h.session("test", other, nil)
	require.NoError(t, err)
	require.NoError(t, s2.Close())
	select {
	case <-s.Done():
		t.Fatal("a vault read again under the same passphrase ends nothing")
	default:
	}

	writeVault(t, h.rt, []byte("battery staple"), baseEntries(t))
	_, err = h.session("dev", devTarget, nil)
	require.Equal(t, agent.CodeLocked, code(t, err))
	st, err := h.client.Status(context.Background())
	require.NoError(t, err)
	require.True(t, st.Locked)
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
}

// Stopping the agent ends its sessions and makes Serve return.
func TestAgent_Stop(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	h.unlock()
	s, err := h.session("dev", devTarget, nil)
	require.NoError(t, err)
	require.NoError(t, h.client.Stop(context.Background()))
	select {
	case err := <-h.served:
		require.NoError(t, err)
		h.served <- nil
	case <-time.After(10 * time.Second):
		t.Fatal("the agent did not stop")
	}
	<-s.Done()
	_, err = os.Stat(h.socket)
	require.ErrorIs(t, err, os.ErrNotExist, "the agent's socket is removed")
}

// A request that gives up before it is answered leaves nothing waiting.
func TestSession_CallerGoesAway(t *testing.T) {
	t.Parallel()
	h := start(t, agent.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	waiting := make(chan struct{}, 1)
	got := make(chan error, 1)
	go func() {
		_, err := h.client.Session(ctx, agent.SessionRequest{Entry: "dev", Target: devTarget}, func(agent.State) { waiting <- struct{}{} })
		got <- err
	}()
	<-waiting
	cancel()
	require.ErrorIs(t, <-got, context.Canceled)
	require.Eventually(t, func() bool {
		st, err := h.client.Status(context.Background())
		return err == nil && len(st.Pending) == 0 && len(st.Recent) == 1 && st.Recent[0].Outcome == agent.OutcomeGone
	}, 5*time.Second, 10*time.Millisecond)
}
