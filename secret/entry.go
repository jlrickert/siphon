package secret

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jlrickert/siphon/engine"
)

// Entry is one password, the address it may be used for, and how a use is
// approved.
type Entry struct {
	// Bound is the one address the password may be used for. The agent logs
	// in there and nowhere else, whatever a request names.
	Bound Binding `json:"bound"`
	// Password is the password itself. It is left out of JSON, so an entry
	// marshalled anywhere but the sealed vault gives nothing away.
	Password []byte `json:"-"`
	// Policy says when a person is asked. The zero value asks every time.
	Policy Policy `json:"policy"`
}

// Info is an entry without its password.
type Info struct {
	Name   string  `json:"name"`
	Bound  Binding `json:"bound"`
	Policy Policy  `json:"policy"`
}

// Policy says when a use of an entry needs a person's yes. It is kept in
// the vault, not in configuration: a program that can edit a config file
// must not be able to approve itself.
type Policy uint8

const (
	// PolicyAsk asks every time. It is the zero value, so an entry that
	// says nothing asks.
	PolicyAsk Policy = iota
	// PolicyOnce asks the first time after the agent is unlocked, and
	// remembers the yes until it is locked.
	PolicyOnce
	// PolicyAllow never asks: the password is used for any program of the
	// user that asks, an AI included.
	PolicyAllow
)

var policyNames = []string{PolicyAsk: "ask", PolicyOnce: "once", PolicyAllow: "allow"}

func (p Policy) valid() bool { return int(p) < len(policyNames) }

// String is the policy's name: ask, once or allow.
func (p Policy) String() string {
	if p.valid() {
		return policyNames[p]
	}
	return "policy(" + strconv.Itoa(int(p)) + ")"
}

// ParsePolicy reads a policy's name.
func ParsePolicy(name string) (Policy, error) {
	for i, n := range policyNames {
		if n == name {
			return Policy(i), nil
		}
	}
	return PolicyAsk, fmt.Errorf("%q is not a policy: use ask, once or allow", name)
}

// MarshalText writes the policy's name.
func (p Policy) MarshalText() ([]byte, error) {
	if !p.valid() {
		return nil, fmt.Errorf("%d is not a policy", p)
	}
	return []byte(p.String()), nil
}

// UnmarshalText reads a policy's name.
func (p *Policy) UnmarshalText(text []byte) error {
	v, err := ParsePolicy(string(text))
	if err != nil {
		return err
	}
	*p = v
	return nil
}

// Binding is the full address a password may be used for: the engine, the
// server, the user, and the SSH host the server is reached through. A
// request is served only when its target is that address
// ([Binding.Matches]), and the agent then dials the binding, never the
// request.
type Binding struct {
	Kind engine.Kind `json:"kind"`
	// Host and Port are the server, as the SSH host sees it when there is
	// one. Socket is a unix socket on this machine instead. Exactly one of
	// Host and Socket is set.
	Host   string `json:"host,omitempty"`
	Port   int    `json:"port,omitempty"`
	Socket string `json:"socket,omitempty"`
	User   string `json:"user"`
	// SSH is the SSH host; the zero value when the server is reached
	// directly.
	SSH Route `json:"ssh,omitzero"`
}

// Route is the SSH host of a binding.
type Route struct {
	Host string `json:"host"`
	// Port and User are left to the ssh configuration when zero.
	Port int    `json:"port,omitempty"`
	User string `json:"user,omitempty"`
	// ConfigFile is the ssh configuration the route is read from, when it
	// is not the user's own. It is part of the binding because it decides
	// which machine Host names: a request cannot point the agent at
	// another configuration.
	ConfigFile string `json:"config_file,omitempty"`
}

// IsZero reports whether r names no SSH host.
func (r Route) IsZero() bool { return r == Route{} }

// serverKinds are the engines whose targets take a password: those with
// servers. A SQLite database is a file and has none.
var serverKinds = map[engine.Kind]bool{engine.MariaDB: true, engine.PostgreSQL: true}

// BindingFor is the binding of t: its engine, address, user and SSH route.
// t's port must already be filled in (a port of zero is the engine's
// default, which only the engine knows).
func BindingFor(t engine.Target) (Binding, error) {
	b := Binding{
		Kind:   t.Kind,
		Host:   t.Address.Host,
		Port:   t.Address.Port,
		Socket: t.Address.Socket,
		User:   t.User,
		SSH:    Route{Host: t.Via.Host, Port: t.Via.Port, User: t.Via.User, ConfigFile: t.Via.ConfigFile},
	}
	if t.Address.Path != "" {
		return Binding{}, fmt.Errorf("%s is a file and takes no password", t.Label())
	}
	if err := b.Validate(); err != nil {
		return Binding{}, fmt.Errorf("%s: %w", t.Label(), err)
	}
	return b, nil
}

// Validate reports whether b is a binding the agent can log in through.
func (b Binding) Validate() error {
	switch {
	case !b.Kind.Valid():
		return fmt.Errorf("%q is not an engine siphon knows", b.Kind)
	case !serverKinds[b.Kind]:
		return fmt.Errorf("%s keeps a database in a file, which takes no password", b.Kind)
	case b.User == "":
		return errors.New("a binding needs the user who logs in")
	case (b.Host == "") == (b.Socket == ""):
		return errors.New("a binding needs a host or a socket, and not both")
	case b.Host != "" && (b.Port <= 0 || b.Port > 65535):
		return fmt.Errorf("a binding needs the server's port (%d is not one)", b.Port)
	case b.Socket != "" && b.Port != 0:
		return errors.New("a binding to a socket has no port")
	case b.Socket != "" && !b.SSH.IsZero():
		return errors.New("a socket is on this machine, not behind an SSH host")
	case strings.HasPrefix(b.Host, "-"):
		return fmt.Errorf("%q cannot be a host", b.Host)
	}
	r := b.SSH
	switch {
	case r.Host == "" && !r.IsZero():
		return errors.New("an SSH route needs its host")
	case r.Port < 0 || r.Port > 65535:
		return fmt.Errorf("%d is not a port", r.Port)
	case strings.HasPrefix(r.Host, "-") || strings.HasPrefix(r.User, "-"):
		return errors.New("an SSH host or user cannot start with -")
	}
	return nil
}

// Matches reports whether t is the address b is bound to: the same engine,
// server, user and SSH host. t's port must already be filled in, as for
// [BindingFor]; a port of zero matches no binding. The database is not
// part of the address.
func (b Binding) Matches(t engine.Target) bool {
	return t.Address.Path == "" &&
		t.Kind == b.Kind &&
		t.Address.Host == b.Host &&
		t.Address.Port == b.Port &&
		t.Address.Socket == b.Socket &&
		t.User == b.User &&
		t.Via.Host == b.SSH.Host &&
		t.Via.Port == b.SSH.Port &&
		t.Via.User == b.SSH.User &&
		t.Via.ConfigFile == b.SSH.ConfigFile
}

// Address is where b's server is, as host:port or the socket's path.
func (b Binding) Address() engine.Address {
	if b.Socket != "" {
		return engine.Address{Socket: b.Socket}
	}
	return engine.Address{Host: b.Host, Port: b.Port}
}

// String says the binding as a person would read it:
// "mariadb siphon@db:3306 through SSH deploy@bastion:22".
func (b Binding) String() string {
	s := string(b.Kind) + " " + b.User + "@" + b.Address().String()
	if !b.SSH.IsZero() {
		s += " through SSH " + b.SSH.String()
	}
	return s
}

// String says the route as user@host:port, leaving out what it leaves to
// the ssh configuration.
func (r Route) String() string {
	s := r.Host
	if r.User != "" {
		s = r.User + "@" + s
	}
	if r.Port != 0 {
		s += ":" + strconv.Itoa(r.Port)
	}
	if r.ConfigFile != "" {
		s += " (as " + r.ConfigFile + " says)"
	}
	return s
}

// String shows the entry without its password, so one printed by mistake
// gives nothing away.
func (e Entry) String() string {
	return fmt.Sprintf("{%s %s [password]}", e.Bound, e.Policy)
}

// GoString hides the password from %#v too.
func (e Entry) GoString() string { return "secret.Entry" + e.String() }
