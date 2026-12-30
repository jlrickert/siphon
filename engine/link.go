package engine

import (
	"context"
	"net"
)

// Connector turns a Target into a Link. It is the one place a credential is
// used. Package connect has the one that logs in with what the Target says;
// a caller that keeps passwords to itself gives siphon a Connector of its
// own, whose links are already logged in (Login.Preauthenticated, and
// package login to do it with).
type Connector interface {
	Connect(ctx context.Context, t Target, need Need) (Link, error)
}

// Need is what a Link must provide.
type Need struct {
	// Database is the database the link is for, and no other; empty is the
	// server.
	Database string
	// Tools: client programs (dump and load tools) will connect too, so the
	// link must offer them an address they can reach: a socket, or a host
	// and port. Without it a link may serve only the Go driver.
	Tools bool
	// ToolSocket is the file name a socket served to the tools must have
	// (Engine.ToolSocket); empty when any name will do.
	ToolSocket string
}

// Link is a live way to reach a Target: open, possibly holding an SSH
// connection or a logged-in session, until Close.
type Link interface {
	// Dial opens a connection for the engine's Go driver, which logs in over
	// it as Login says.
	Dial(ctx context.Context) (net.Conn, error)
	// Login is how the driver logs in over a connection from Dial.
	Login() Login
	// Tools is how client programs reach the target. Without Need.Tools only
	// its Path is set, for a database that is a file: the Go driver opens it
	// by that too.
	Tools() ToolAccess
	// Diagnostic is what the carrier reported, such as the SSH host refusing
	// a forward, to attach to an error that would otherwise only say the
	// connection dropped. Empty when there is nothing.
	Diagnostic() string
	// Close ends the link and everything it holds open.
	Close() error
}

// Login is how a client logs in over a link.
type Login struct {
	// User is who logs in.
	User string
	// Password is empty when the far end needs none, and always when
	// Preauthenticated.
	Password string
	// Preauthenticated: the far end has logged in to the server itself (as
	// package login does). A client sends any user and no password, and asks
	// for no TLS: the socket is local, and TLS to the server is the far
	// end's.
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
}
