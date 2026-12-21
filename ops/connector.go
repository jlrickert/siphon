package ops

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/engine"
)

// connector picks a connector per target: the agent's for a target whose
// password is in the vault, the direct one for every other.
type connector struct {
	direct engine.Connector
	agent  *agentConnector
}

func (c *connector) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	if _, ok := t.Credential.(engine.Secret); ok {
		return c.agent.Connect(ctx, t, need)
	}
	return c.direct.Connect(ctx, t, need)
}

// Sessions asks the agent for a session. ClientSessions makes one of an
// agent.Client; tests give their own.
type Sessions interface {
	Session(ctx context.Context, req agent.SessionRequest, onState func(agent.State)) (AgentSession, error)
}

// AgentSession is a session of the agent: a socket whose every connection
// the agent has logged in to the database.
type AgentSession interface {
	// Socket is the session's unix socket.
	Socket() string
	// Close ends the session.
	Close() error
}

// ClientSessions asks the agent c talks to.
func ClientSessions(c *agent.Client) Sessions { return clientSessions{c} }

type clientSessions struct{ c *agent.Client }

func (s clientSessions) Session(ctx context.Context, req agent.SessionRequest, onState func(agent.State)) (AgentSession, error) {
	session, err := s.c.Session(ctx, req, onState)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// agentConnector reaches a target whose password is in the vault: it asks
// the agent for a session, which logs in itself, and links to the
// session's socket. No password passes through it.
type agentConnector struct {
	sessions Sessions
	inv      Invocation
}

func (a *agentConnector) Connect(ctx context.Context, t engine.Target, need engine.Need) (engine.Link, error) {
	s, ok := t.Credential.(engine.Secret)
	if !ok {
		return nil, fmt.Errorf("%s: its password is not in the vault", t.Label())
	}
	// The agent reads the address and the route; the credential is the
	// entry, named apart.
	sent := t
	sent.Credential = nil
	req := agent.SessionRequest{
		Entry: s.Entry, Target: sent, Database: need.Database,
		ToolSocket: need.ToolSocket, Purpose: a.inv.purpose(need),
	}
	waited := false
	onState := func(st agent.State) {
		waited = true
		if a.inv.OnWait != nil {
			a.inv.OnWait(Wait{Entry: s.Entry, For: WaitFor(st.For), Until: st.Until})
		}
	}
	session, err := a.sessions.Session(ctx, req, onState)
	if waited && a.inv.OnWait != nil {
		a.inv.OnWait(Wait{Entry: s.Entry, For: WaitDone, Err: err})
	}
	if err != nil {
		if errors.Is(err, agent.ErrNotRunning) {
			return nil, fmt.Errorf("%s: its password is in the vault entry %s, and %w (siphon agent start starts one)", t.Label(), s.Entry, err)
		}
		return nil, fmt.Errorf("%s: %w", t.Label(), err)
	}
	login := engine.Login{User: t.User, Preauthenticated: true}
	l := &agentLink{session: session, login: login}
	if need.Tools {
		l.tools = engine.ToolAccess{Socket: session.Socket(), Database: need.Database, Login: login, Tools: t.Tools}
	}
	return l, nil
}

// agentLink is a link to an agent's session: every connection to its
// socket is logged in already.
type agentLink struct {
	session AgentSession
	login   engine.Login
	tools   engine.ToolAccess

	once sync.Once
	err  error
}

// Dial connects to the session's socket. Dialing a unix socket with net
// is an exception to the runtime rule, as for the tools' sockets.
func (l *agentLink) Dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", l.session.Socket())
}

func (l *agentLink) Login() engine.Login      { return l.login }
func (l *agentLink) Tools() engine.ToolAccess { return l.tools }
func (l *agentLink) Diagnostic() string       { return "" }
func (l *agentLink) Close() error             { l.once.Do(func() { l.err = l.session.Close() }); return l.err }
