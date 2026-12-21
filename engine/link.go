package engine

import (
	"context"
	"net"
)

// Connector turns a Target into a Link. It is the one place a credential is
// used: the direct connector logs in with a password from configuration, and
// the agent's connector asks the agent for a session that is already logged
// in, so the process holding the Link never sees a password.
type Connector interface {
	Connect(ctx context.Context, t Target, need Need) (Link, error)
}

// Need is what a Link must provide.
type Need struct {
	// Database is the database the link is for; empty is the server. An
	// agent session is for this database and no other.
	Database string
	// Tools: client programs (dump and load tools) will connect too, so the
	// link must offer them an address they can reach: a socket, or a host
	// and port. Without it a link may serve only the Go driver.
	Tools bool
	// ToolSocket is the file name a socket served to the tools must have
	// (Engine.ToolSocket); empty when any name will do.
	ToolSocket string
	// Purpose says why, in the words of the operation ("transfer shop to
	// dst"). It is shown to a person asked to approve, beside what the agent
	// itself knows about the request.
	Purpose string
}

// Link is a live way to reach a Target: open, possibly holding an SSH
// connection or an agent session, until Close.
type Link interface {
	// Dial opens a connection for the engine's Go driver. Behind an SSH host
	// it is a channel of that connection; to an agent session, a connection
	// to its socket. The driver logs in over it as Login says.
	Dial(ctx context.Context) (net.Conn, error)
	// Login is how the driver logs in over a connection from Dial.
	Login() Login
	// Tools is how client programs reach the target. It is the zero value
	// when the link was made without Need.Tools.
	Tools() ToolAccess
	// Diagnostic is what the carrier reported, such as the SSH host refusing
	// a forward, to attach to an error that would otherwise only say the
	// connection dropped. Empty when there is nothing.
	Diagnostic() string
	// Close ends the link: its SSH connection, its agent session, its
	// sockets.
	Close() error
}

// Login is how a client logs in over a link.
type Login struct {
	// User is who logs in.
	User string
	// Password is empty when the far end needs none, and always when
	// Preauthenticated.
	Password string
	// Preauthenticated: the far end is an agent session that logs in to the
	// server itself. A client sends any user and no password, and asks for
	// no TLS: the socket is local, and TLS to the server is the agent's.
	Preauthenticated bool
}

// ToolAccess is how a client program reaches a target. Exactly one of
// Socket, Host or Path is set.
type ToolAccess struct {
	// Socket is a unix socket the tools connect to.
	Socket string
	// Host and Port are a server the tools reach directly.
	Host string
	Port int
	// Path is a database file (SQLite).
	Path string
	// Database is the database to work in.
	Database string
	// Login is how the tools log in. With a Password the engine writes it
	// into a private file of the plan, never into an argument or the
	// environment.
	Login Login
	// Tools overrides where a client program is found, as Target.Tools.
	Tools map[string]string
}

// Hopper opens SSH hops. The transport package is the one in siphon; the
// direct connector and the agent are given one, so neither depends on how
// SSH is carried.
type Hopper interface {
	// Open reaches far, an address as the SSH host sees it, through route.
	// Nothing is listened on until ToolSocket is called.
	Open(ctx context.Context, route SSHRoute, far Address) (Hop, error)
}

// Hop is an open SSH connection to one address beyond the SSH host.
type Hop interface {
	// Dial opens a connection to the far address.
	Dial(ctx context.Context) (net.Conn, error)
	// ToolSocket serves a unix socket, in a new private directory and with
	// the file name given (Engine.ToolSocket, or any name when empty), whose
	// every connection is carried to the far address. It returns the
	// socket's path. No TCP port is ever opened locally.
	ToolSocket(name string) (string, error)
	// Diagnostic is what the carrier reported, as Link.Diagnostic.
	Diagnostic() string
	// Close ends the hop and removes its socket.
	Close() error
}
