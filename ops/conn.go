package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/engine"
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
	// Password says where the password comes from: password, env NAME,
	// command, secret NAME; empty for none.
	Password string `json:"password,omitempty"`
	// Problem is why the connection cannot be used as it is.
	Problem string `json:"problem,omitempty"`
}

// ConnList lists the configured connections. It reads no password and
// runs nothing.
func (o *Ops) ConnList(_ context.Context, inv Invocation, _ ConnListRequest) (*ConnListResult, error) {
	result, err := o.connList(inv)
	return result, wrap(OpConnList, err)
}

func (o *Ops) connList(inv Invocation) (*ConnListResult, error) {
	c, err := o.begin(inv)
	if err != nil {
		return nil, err
	}
	// Resolved only to be described: a password variable need not be set.
	described := *c.resolver
	described.Getenv = func(string) string { return "set" }
	result := &ConnListResult{Connections: []ConnInfo{}}
	for _, name := range c.resolver.Names() {
		conn := c.cfg.Connections[name]
		info := ConnInfo{Name: name, Password: passwordSource(conn)}
		if conn.ReadOnly != nil {
			info.ReadOnly = *conn.ReadOnly
		}
		t, err := described.Resolve(name, config.RefOptions{})
		if err != nil {
			info.Problem = err.Error()
			if conn.Engine != nil {
				info.Engine = *conn.Engine
			}
		} else {
			t = o.normalise(t)
			info.Engine, info.Address, info.Database = t.Kind, t.Address.String(), t.Database
			if !t.Via.IsZero() {
				info.SSH = t.Via.Host
				if t.Via.User != "" {
					info.SSH = t.Via.User + "@" + info.SSH
				}
				if t.Via.Port != 0 {
					info.SSH += ":" + strconv.Itoa(t.Via.Port)
				}
			}
		}
		result.Connections = append(result.Connections, info)
	}
	return result, nil
}

func passwordSource(c *config.ConnectionConfig) string {
	switch {
	case c == nil:
		return ""
	case c.Password != nil:
		return "password"
	case c.PasswordEnv != nil:
		return "env " + *c.PasswordEnv
	case c.PasswordCommand != nil:
		return "command"
	case c.Secret != nil:
		return "secret " + *c.Secret
	}
	return ""
}

// Tier chooses which configuration file a change is written to: user (the
// default), project or local.
type Tier struct {
	Project bool `json:"project,omitempty" yaml:"-" jsonschema:"write the project's configuration (.siphon/config.yaml)"`
	Local   bool `json:"local,omitempty" yaml:"-" jsonschema:"write the project's local configuration (.siphon/config.local.yaml)"`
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

// ConnAddRequest adds a connection to a configuration file, by a URL or by
// its fields. A password is never given here: password_env names the
// variable that holds it, and secret the vault's entry.
type ConnAddRequest struct {
	Name string `json:"name" yaml:"-" flag:"-" jsonschema:"the connection's name"`
	URL  string `json:"url,omitempty" yaml:"-" flag:"-" jsonschema:"engine, host, port, user and database in one: mariadb://app@db:3306/shop"`

	Engine   string `json:"engine,omitempty" yaml:"-" jsonschema:"the database engine: mariadb, postgresql or sqlite"`
	Host     string `json:"host,omitempty" yaml:"-" jsonschema:"the server's host; with ssh, as the SSH host sees it"`
	Port     int    `json:"port,omitempty" yaml:"-" jsonschema:"the server's port; 0 is the engine's"`
	Socket   string `json:"socket,omitempty" yaml:"-" jsonschema:"a unix socket on this machine, instead of host and port"`
	Path     string `json:"path,omitempty" yaml:"-" jsonschema:"the database file of a sqlite connection"`
	User     string `json:"user,omitempty" yaml:"-" jsonschema:"the user who logs in"`
	Database string `json:"database,omitempty" yaml:"-" jsonschema:"the one database of the connection; without it the connection is a server"`

	PasswordEnv string `json:"password_env,omitempty" yaml:"-" jsonschema:"the environment variable that holds the password"`
	Secret      string `json:"secret,omitempty" yaml:"-" jsonschema:"the vault entry the agent logs in with (siphon secret set NAME --for CONNECTION)"`
	SSH         string `json:"ssh,omitempty" yaml:"-" jsonschema:"reach it through this SSH host: [user@]host[:port]"`
	ReadOnly    bool   `json:"readonly,omitempty" yaml:"-" jsonschema:"refuse writes through this connection"`
	Tier
}

// ConnChangeResult says which file a connection was written to.
type ConnChangeResult struct {
	Name string `json:"name"`
	File string `json:"file"`
}

// ConnAdd adds a connection to a configuration file, keeping what else the
// file holds as it was, comments included. A connection that would not
// resolve, or one the file already has, is refused and nothing is written.
func (o *Ops) ConnAdd(_ context.Context, inv Invocation, req ConnAddRequest) (*ConnChangeResult, error) {
	result, err := o.connAdd(inv, req)
	return result, wrap(OpConnAdd, err)
}

func (o *Ops) connAdd(_ Invocation, req ConnAddRequest) (*ConnChangeResult, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("%w: a connection needs a name", errInvalid)
	}
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	conn := &config.ConnectionConfig{}
	str := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	if req.URL != "" {
		if req.Engine != "" || req.Host != "" || req.Port != 0 || req.Socket != "" || req.Path != "" || req.User != "" || req.Database != "" {
			return nil, fmt.Errorf("%w: a URL says the engine and the address; give it or the fields, not both", errInvalid)
		}
		conn.URL = &req.URL
	} else {
		if req.Engine == "" {
			return nil, fmt.Errorf("%w: give a URL, or engine and the address", errInvalid)
		}
		kind := engine.Kind(req.Engine)
		conn.Engine = &kind
		conn.Host, conn.Socket, conn.Path, conn.User, conn.Database = str(req.Host), str(req.Socket), str(req.Path), str(req.User), str(req.Database)
		if req.Port != 0 {
			conn.Port = &req.Port
		}
	}
	conn.PasswordEnv, conn.Secret = str(req.PasswordEnv), str(req.Secret)
	if req.ReadOnly {
		conn.ReadOnly = &req.ReadOnly
	}
	if req.SSH != "" {
		route, err := config.ParseSSHRef(req.SSH)
		if err != nil {
			return nil, err
		}
		conn.SSH = &config.SSHConfig{Host: &route.Host}
		if route.User != "" {
			conn.SSH.User = &route.User
		}
		if route.Port != 0 {
			conn.SSH.Port = &route.Port
		}
	}

	// Resolved alone first, so an incomplete connection is refused before
	// anything is written.
	check := &config.Resolver{
		Config: &config.Config{Connections: map[string]*config.ConnectionConfig{req.Name: conn}},
		Getenv: func(string) string { return "set" },
	}
	if _, err := check.Resolve(req.Name, config.RefOptions{}); err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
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
	Name string `json:"name" yaml:"-" flag:"-" jsonschema:"the connection's name"`
	Tier
}

// ConnRemove removes a connection from a configuration file.
func (o *Ops) ConnRemove(_ context.Context, _ Invocation, req ConnRemoveRequest) (*ConnChangeResult, error) {
	result, err := o.connRemove(req)
	return result, wrap(OpConnRemove, err)
}

func (o *Ops) connRemove(req ConnRemoveRequest) (*ConnChangeResult, error) {
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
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

// ConfigShowRequest shows the configuration.
type ConfigShowRequest struct{}

// ConfigShowResult is the merged configuration, its passwords hidden, and
// what it was read from.
type ConfigShowResult struct {
	Sources []string       `json:"sources"`
	Config  *config.Config `json:"config"`
}

// YAML is the configuration as a file would hold it.
func (r *ConfigShowResult) YAML() ([]byte, error) { return config.MarshalConfig(r.Config) }

// ConfigShow returns the merged configuration with every password hidden.
func (o *Ops) ConfigShow(_ context.Context, inv Invocation, _ ConfigShowRequest) (*ConfigShowResult, error) {
	result, err := o.configShow(inv)
	return result, wrap(OpConfigShow, err)
}

func (o *Ops) configShow(_ Invocation) (*ConfigShowResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.ResetCache()
	cfg, err := o.cfg.Config(true)
	if err != nil {
		return nil, err
	}
	return &ConfigShowResult{Sources: append([]string{}, o.cfg.Sources()...), Config: cfg.Redacted()}, nil
}

// ConfigEditRequest edits a configuration file.
type ConfigEditRequest struct {
	Tier
}

// Editor is how a person edits a file: Edit opens it, by its host path,
// and returns when they are done; Again asks whether to edit again after
// an edit that is not valid.
type Editor interface {
	Edit(ctx context.Context, path string) error
	Again(problem error) bool
}

// ConfigEditResult says what an edit did.
type ConfigEditResult struct {
	File    string `json:"file"`
	Changed bool   `json:"changed"`
	// Resumed: an edit kept from before was taken up.
	Resumed bool `json:"resumed,omitempty"`
}

// ConfigEdit edits a configuration file through a copy in siphon's state
// directory, and writes the file only when the configuration it makes,
// merged with the other files, is valid. An edit that is not, and that the
// editor does not take up again, is kept in the copy, and the next edit
// starts from it.
func (o *Ops) ConfigEdit(ctx context.Context, _ Invocation, req ConfigEditRequest, editor Editor) (*ConfigEditResult, error) {
	result, err := o.configEdit(ctx, req, editor)
	return result, wrap(OpConfigEdit, err)
}

func (o *Ops) configEdit(ctx context.Context, req ConfigEditRequest, editor Editor) (*ConfigEditResult, error) {
	tier, err := req.tier()
	if err != nil {
		return nil, err
	}
	path, err := o.cfg.EditPath(tier)
	if err != nil {
		return nil, err
	}
	rt := o.rt
	result := &ConfigEditResult{File: path}
	original, err := rt.ReadFile(path)
	mode := os.FileMode(0o600)
	switch {
	case err == nil:
		if info, err := rt.Stat(path, true); err == nil {
			mode = info.Mode().Perm()
		}
	case errors.Is(err, fs.ErrNotExist):
		original = nil
	default:
		return nil, err
	}

	copyPath := filepath.Join(o.cfg.Paths.StateRoot, "edit", string(tier)+"-"+filepath.Base(path))
	if _, err := rt.Stat(copyPath, false); err == nil {
		result.Resumed = true
	} else {
		if err := rt.Mkdir(filepath.Dir(copyPath), 0o700, true); err != nil {
			return nil, err
		}
		if err := rt.WriteFile(copyPath, original, 0o600); err != nil {
			return nil, err
		}
	}
	hostCopy, err := rt.HostPath(copyPath)
	if err != nil {
		return nil, err
	}
	for {
		if err := editor.Edit(ctx, hostCopy); err != nil {
			return result, fmt.Errorf("%s is unchanged; the edit is kept in %s: %w", path, hostCopy, err)
		}
		edited, err := rt.ReadFile(copyPath)
		if err != nil {
			return result, err
		}
		if bytes.Equal(edited, original) {
			_ = rt.Remove(copyPath, false)
			return result, nil
		}
		o.mu.Lock()
		_, err = o.cfg.ConfigWith(path, edited)
		if err == nil {
			if err = rt.Mkdir(filepath.Dir(path), 0o755, true); err == nil {
				err = rt.WriteFile(path, edited, mode)
			}
			o.cfg.ResetCache()
			o.mu.Unlock()
			if err != nil {
				return result, err
			}
			_ = rt.Remove(copyPath, false)
			result.Changed = true
			return result, nil
		}
		o.mu.Unlock()
		if !editor.Again(err) {
			return result, fmt.Errorf("%s is unchanged; the edit is kept in %s, and the next edit takes it up: %w", path, hostCopy, err)
		}
	}
}
