package ops

import (
	"context"
	"fmt"
	"io/fs"
	"strconv"

	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/config"
)

// ConnListRequest lists the configured connections.
type ConnListRequest struct{}

// ConnListResult is the configured connections, by name.
type ConnListResult struct {
	Connections []ConnInfo `json:"connections"`
}

// ConnInfo is a connection as it is shown. It never holds a password.
type ConnInfo struct {
	Name     string      `json:"name"`
	Engine   engine.Kind `json:"engine"`
	Address  string      `json:"address"`
	Database string      `json:"database,omitempty"`
	SSH      string      `json:"ssh,omitempty"`
	ReadOnly bool        `json:"readonly,omitempty"`
	// Password says where the password comes from: password, env NAME or
	// command; empty for none.
	Password string `json:"password,omitempty"`
	// Problem is why the connection cannot be used as it is.
	Problem string `json:"problem,omitempty"`
}

// ConnList lists the configured connections. It reads no password and runs
// nothing.
func (o *Ops) ConnList(_ context.Context, _ ConnListRequest) (_ *ConnListResult, err error) {
	defer classify(OpConnList, &err)
	c, err := o.begin()
	if err != nil {
		return nil, err
	}
	// Resolved only to be described: a password variable need not be set.
	c.resolver.Getenv = func(string) string { return "set" }
	result := &ConnListResult{Connections: []ConnInfo{}}
	for _, name := range c.resolver.Names() {
		conn := c.cfg.Connections[name]
		info := ConnInfo{Name: name, Password: passwordSource(conn), ReadOnly: conn.ReadOnly != nil && *conn.ReadOnly}
		if t, err := c.resolve(name, Reach{}); err != nil {
			info.Problem = err.Error()
		} else {
			info.Engine, info.Address, info.Database, info.SSH = t.Kind, t.Address.String(), t.Database, sshRef(t.Via)
		}
		result.Connections = append(result.Connections, info)
	}
	return result, nil
}

// sshRef writes a route as a request's ssh gives it.
func sshRef(route engine.SSHRoute) string {
	ref := route.Host
	if route.User != "" {
		ref = route.User + "@" + ref
	}
	if route.Port != 0 {
		ref += ":" + strconv.Itoa(route.Port)
	}
	return ref
}

func passwordSource(c *config.ConnectionConfig) string {
	switch {
	case c.Password != nil:
		return "password"
	case c.PasswordEnv != nil:
		return "env " + *c.PasswordEnv
	case c.PasswordCommand != nil:
		return "command"
	}
	return ""
}

// Tier chooses which configuration file a change is written to: the user's
// (the default), the project's or its local one.
type Tier struct {
	Project bool `json:"project,omitempty" jsonschema:"write the project's configuration (.siphon/config.yaml)"`
	Local   bool `json:"local,omitempty" jsonschema:"write the project's local configuration (.siphon/config.local.yaml)"`
}

func (t Tier) tier() (config.Tier, error) {
	switch {
	case t.Project && t.Local:
		return "", fmt.Errorf("%w: project and local are two files; choose one", errInvalid)
	case t.Project:
		return config.TierProject, nil
	case t.Local:
		return config.TierLocal, nil
	}
	return config.TierUser, nil
}

// ConnAddRequest adds a connection to a configuration file, by a URL or by its
// fields. A password is never given here: password_env names the variable that
// holds it.
type ConnAddRequest struct {
	Name string `json:"name" flag:"-" jsonschema:"the connection's name"`
	URL  string `json:"url,omitempty" flag:"-" jsonschema:"engine, host, port, user and database in one: mariadb://app@db:3306/shop"`

	Engine   string `json:"engine,omitempty" jsonschema:"the database engine: mariadb, postgresql or sqlite"`
	Host     string `json:"host,omitempty" jsonschema:"the server's host; with ssh, as the SSH host sees it"`
	Port     int    `json:"port,omitempty" jsonschema:"the server's port; 0 is the engine's"`
	Socket   string `json:"socket,omitempty" jsonschema:"a unix socket on this machine, instead of host and port"`
	Path     string `json:"path,omitempty" jsonschema:"the database file of a sqlite connection"`
	User     string `json:"user,omitempty" jsonschema:"the user who logs in"`
	Database string `json:"database,omitempty" jsonschema:"the one database of the connection; without it the connection is a server"`

	Reach
	ReadOnly bool `json:"readonly,omitempty" jsonschema:"refuse writes through this connection"`
	Tier
}

// connection is the configuration req describes.
func (req ConnAddRequest) connection() (*config.ConnectionConfig, error) {
	conn := &config.ConnectionConfig{
		URL: optional(req.URL), Engine: optional(engine.Kind(req.Engine)),
		Host: optional(req.Host), Port: optional(req.Port), Socket: optional(req.Socket), Path: optional(req.Path),
		User: optional(req.User), Database: optional(req.Database),
		PasswordEnv: optional(req.PasswordEnv), ReadOnly: optional(req.ReadOnly),
	}
	if req.SSH != "" {
		route, err := config.ParseSSHRef(req.SSH)
		if err != nil {
			return nil, err
		}
		conn.SSH = &config.SSHConfig{Host: &route.Host, User: optional(route.User), Port: optional(route.Port)}
	}
	return conn, nil
}

// optional is a setting that is left out when it is the zero value.
func optional[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// ConnChangeResult says which file a connection was written to.
type ConnChangeResult struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// ConnAdd adds a connection to a configuration file, keeping what else the file
// holds as it was, comments included. A connection that is not complete, or one
// the file already has, is refused and nothing is written.
func (o *Ops) ConnAdd(_ context.Context, req ConnAddRequest) (_ *ConnChangeResult, err error) {
	defer classify(OpConnAdd, &err)
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	conn, err := req.connection()
	if err != nil {
		return nil, err
	}
	// Checked alone first: merged with another file's it could be complete, and
	// not be what was asked for.
	connections := map[string]*config.ConnectionConfig{req.Name: conn}
	if err := (&config.Config{Connections: connections}).Validate(); err != nil {
		return nil, err
	}
	file, err := o.cfg.EditTier(tier, func(cfg *config.Config) error {
		if _, exists := cfg.Connections[req.Name]; exists {
			return fmt.Errorf("%w: connection %s is in this file already", fs.ErrExist, req.Name)
		}
		if cfg.Connections == nil {
			cfg.Connections = map[string]*config.ConnectionConfig{}
		}
		cfg.Connections[req.Name] = conn
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ConnChangeResult{Name: req.Name, File: file}, nil
}

// ConnRemoveRequest removes a connection from a configuration file.
type ConnRemoveRequest struct {
	Name string `json:"name" flag:"-" jsonschema:"the connection's name"`
	Tier
}

// ConnRemove removes a connection from a configuration file.
func (o *Ops) ConnRemove(_ context.Context, req ConnRemoveRequest) (_ *ConnChangeResult, err error) {
	defer classify(OpConnRemove, &err)
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	file, err := o.cfg.EditTier(tier, func(cfg *config.Config) error {
		if _, exists := cfg.Connections[req.Name]; !exists {
			return fmt.Errorf("%w: %s is not in this file", config.ErrConnectionNotFound, req.Name)
		}
		delete(cfg.Connections, req.Name)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &ConnChangeResult{Name: req.Name, File: file}, nil
}
