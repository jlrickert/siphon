// Package ops is siphon's operations as a person asks for them: by the names
// in the configuration, with the defaults filled in.
//
// Each operation has one request type and one result type, and is a method of
// Ops. It resolves the request's references with the configuration, fills in
// what they leave open, and calls the library.
//
// Things to keep true:
//
//   - A request is the one definition of an operation's options. Its struct
//     tags say how each is given: json is its name everywhere; jsonschema what
//     it is, for a flag's help and the configuration's schema; flag its flag,
//     when that is not the name with - for _ ("-" is an argument and no flag,
//     ",array" a list that is not split on commas); short its one-letter flag;
//     and yaml, of a transfer only, its key in a profile ("-" keeps it out).
//     The zero value of a field is its default.
//   - A profile fills in what the request does not give, and nothing that what
//     it gives rules out (alternatives).
//   - Each call reads the configuration again, and makes its own client and
//     connector, so a password_command runs once per call.
//   - ops never prints. How a run goes is told to its onEvent, and everything
//     else is in the result, which is returned beside the error of a run that
//     did part of its work.
//   - Every error is an *Error with a Code, for a program to act on.
package ops

import (
	"errors"
	"fmt"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/engine/sqlite"
	"github.com/jlrickert/siphon/internal/config"
)

// The names of the operations, as their envelopes give them.
const (
	OpPing          = "ping"
	OpInspect       = "inspect"
	OpQuery         = "query"
	OpTransfer      = "transfer"
	OpBackup        = "backup"
	OpBackupList    = "backup-list"
	OpBackupVerify  = "backup-verify"
	OpBackupExtract = "backup-extract"
	OpRestore       = "restore"
	OpConnList      = "conn-list"
	OpConnAdd       = "conn-add"
	OpConnRemove    = "conn-remove"
	OpConfigShow    = "config-show"
	OpConfigEdit    = "config-edit"
)

// Engines returns every engine siphon has, for Options.Engines.
func Engines() []engine.Engine {
	return []engine.Engine{mariadb.New(), postgres.New(), sqlite.New()}
}

// Options configure Ops.
type Options struct {
	// Runtime does all of the I/O. Required.
	Runtime *toolkit.Runtime
	// ConfigPath, when set, is the one configuration file read: no tiers.
	ConfigPath string
	// Interactive: a person is at the terminal, whom ssh may ask.
	Interactive bool
	// Engines are the engines operations can use. Nil is Engines().
	Engines []engine.Engine
	// LookPath finds a client program. Nil looks on the runtime's PATH.
	LookPath func(name string) (string, error)
}

// Ops runs operations.
type Ops struct {
	opts   Options
	rt     *toolkit.Runtime
	cfg    *config.Service
	byKind map[engine.Kind]engine.Engine
}

// New returns Ops, for the project the runtime's working directory is in.
func New(opts Options) (*Ops, error) {
	if opts.Runtime == nil {
		return nil, errors.New("ops: a runtime is required")
	}
	wd, err := opts.Runtime.Getwd()
	if err != nil {
		return nil, err
	}
	svc, err := config.NewService(opts.Runtime, wd)
	if err != nil {
		return nil, err
	}
	svc.ConfigPath = opts.ConfigPath
	if opts.Engines == nil {
		opts.Engines = Engines()
	}
	o := &Ops{opts: opts, rt: opts.Runtime, cfg: svc, byKind: map[engine.Kind]engine.Engine{}}
	for _, e := range opts.Engines {
		o.byKind[e.Kind()] = e
	}
	return o, nil
}

// call is what one call of an operation uses: the configuration as it is now,
// a resolver over it, and a client with a connector of its own.
type call struct {
	o        *Ops
	cfg      *config.Config
	resolver *config.Resolver
	client   *siphon.Client
	// backups is the backup directory.
	backups string
	// identity is the file the request names for its private key.
	identity string
}

// begin reads the configuration for a call.
func (o *Ops) begin() (*call, error) {
	cfg, _, err := o.cfg.Load()
	if err != nil {
		return nil, err
	}
	var options []connect.Option
	if o.opts.Interactive {
		options = append(options, connect.Interactive)
	}
	c := &call{o: o, cfg: cfg, resolver: o.cfg.Resolver(cfg), backups: o.cfg.BackupRoot(cfg)}
	c.client, err = siphon.New(siphon.Options{
		Runtime: o.rt, Engines: o.opts.Engines, Connector: connect.Direct(o.rt, options...), LookPath: o.opts.LookPath, Identities: c.identities,
	})
	return c, err
}

// beginReading is begin for what reads a backup, with the key the request gives.
func (o *Ops) beginReading(key Unlock) (*call, error) {
	c, err := o.begin()
	if err == nil {
		c.identity = key.Identity
	}
	return c, err
}

// engine returns the engine of kind k.
func (o *Ops) engine(k engine.Kind) (engine.Engine, error) {
	e, ok := o.byKind[k]
	if !ok {
		return nil, fmt.Errorf("%w: %q", siphon.ErrUnknownEngine, k)
	}
	return e, nil
}

// Reach adjusts how a reference is reached. It is for a URL, which has nowhere
// else to say it, and overrides a connection's own values.
type Reach struct {
	SSH         string `json:"ssh,omitempty" jsonschema:"reach it through this SSH host: [user@]host[:port]"`
	PasswordEnv string `json:"password_env,omitempty" jsonschema:"the environment variable that holds the password"`
}

// resolve turns a reference into a target, with the engine's port when it
// names none.
func (c *call) resolve(ref string, reach Reach) (engine.Target, error) {
	t, err := c.resolver.Resolve(ref, config.RefOptions{SSH: reach.SSH, PasswordEnv: reach.PasswordEnv})
	return c.o.withPort(t), err
}

func (o *Ops) withPort(t engine.Target) engine.Target {
	if e, ok := o.byKind[t.Kind]; ok && t.Address.Host != "" && t.Address.Port == 0 {
		t.Address.Port = e.Caps().DefaultPort
	}
	return t
}

// path is a path as a person gives it, with a leading ~ expanded.
func (o *Ops) path(p string) string {
	home, _ := o.rt.GetHome()
	return config.ExpandPath(p, home)
}

// errInvalid is a request that says something impossible.
var errInvalid = siphon.ErrInvalidRequest
