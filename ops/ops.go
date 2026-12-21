// Package ops is siphon's operations as a person or a program asks for
// them: by the names in the configuration, with the defaults filled in.
//
// Each operation has one request type and one result type. The request is
// the single definition of the operation's options: the command line binds
// its flags to the request's fields (their json names, and the flag and
// short tags), a transfer profile in the configuration decodes into
// TransferRequest, and the MCP server takes the requests as its tools'
// input. Every result and error can be written as a versioned JSON
// envelope (NewEnvelope).
//
// ops owns what lies between a request and the library: resolving
// references with the configuration, filling in the engine's default port,
// table groups, times such as 7d, default names (a destination on a server
// takes the source's database name; a backup is named
// <connection>-<database>-<date>-<time> unless backup_name_format says
// otherwise), the recovery backup a transfer takes first, the write policy
// of the caller (Invocation.AllowWrites), and the connectors: the direct one
// for passwords from the configuration, and the agent's for those in the
// vault, which never pass through ops.
//
// ops reads configuration files and the vault, through the runtime, and
// never prints: what it tells a caller goes to the Invocation's callbacks.
package ops

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/engine/mariadb"
	"github.com/jlrickert/siphon/engine/postgres"
	"github.com/jlrickert/siphon/engine/sqlite"
	"github.com/jlrickert/siphon/secret"
	"github.com/jlrickert/siphon/transport"
)

// The environment variables ops reads.
const (
	// EnvVault is the vault's path, as the runtime reads it. By default it
	// is vault in siphon's data directory.
	EnvVault = "SIPHON_VAULT"
	// EnvAgentSocket is the agent's socket, a host path. By default it is
	// agent/agent.sock in siphon's state directory.
	EnvAgentSocket = "SIPHON_AGENT_SOCK"
)

// DefaultChunkRows is the size above which a table is split into key
// ranges, on an engine that moves rows in parallel, when a request says
// nothing (ChunkRows 0).
const DefaultChunkRows = 100_000

// Engines returns every engine siphon has, for Options.Engines.
func Engines() []engine.Engine {
	return []engine.Engine{mariadb.New(), postgres.New(), sqlite.New()}
}

// Options configure Ops.
type Options struct {
	// Runtime does all of the I/O. Required.
	Runtime *toolkit.Runtime
	// Config reads the configuration. Nil reads it for the runtime's
	// working directory, or only ConfigPath when that is set.
	Config *config.Service
	// ConfigPath, when Config is nil, is the one configuration file read:
	// no tiers.
	ConfigPath string
	// Engines are the engines operations can use. Nil is Engines().
	Engines []engine.Engine
	// LookPath finds a client program. Nil looks on the runtime's PATH.
	LookPath func(name string) (string, error)
	// Hopper carries targets behind an SSH host for the direct connector.
	// Nil is the transport package's, made per call so that it can prompt
	// when the call is Interactive.
	Hopper engine.Hopper
	// Sessions asks the agent for sessions. Nil asks the agent on its
	// socket (EnvAgentSocket).
	Sessions Sessions
	// Connector, when set, is used for every target instead of the
	// connectors ops makes per call. It is for tests.
	Connector engine.Connector
	// VaultParams is the cost of a new vault's key. Zero is
	// secret.DefaultParams; tests make it cheap.
	VaultParams secret.Params
}

// Ops runs operations. It is safe for concurrent use: each call reads the
// configuration again and makes its own client and connectors.
type Ops struct {
	rt       *toolkit.Runtime
	cfg      *config.Service
	engines  []engine.Engine
	byKind   map[engine.Kind]engine.Engine
	lookPath func(string) (string, error)
	hopper   engine.Hopper
	sessions Sessions
	connect  engine.Connector
	params   secret.Params

	// mu is held while the configuration is read: config.Service caches
	// what it read, for one caller at a time.
	mu sync.Mutex
}

// New returns Ops.
func New(opts Options) (*Ops, error) {
	if opts.Runtime == nil {
		return nil, errors.New("ops: a runtime is required")
	}
	if opts.Config == nil {
		wd, err := opts.Runtime.Getwd()
		if err != nil {
			return nil, err
		}
		svc, err := config.NewService(opts.Runtime, wd)
		if err != nil {
			return nil, err
		}
		svc.ConfigPath = opts.ConfigPath
		opts.Config = svc
	}
	if opts.Engines == nil {
		opts.Engines = Engines()
	}
	o := &Ops{
		rt: opts.Runtime, cfg: opts.Config, engines: opts.Engines, byKind: map[engine.Kind]engine.Engine{},
		lookPath: opts.LookPath, hopper: opts.Hopper, sessions: opts.Sessions, connect: opts.Connector,
		params: opts.VaultParams,
	}
	if o.params == (secret.Params{}) {
		o.params = secret.DefaultParams
	}
	for _, e := range opts.Engines {
		if e == nil {
			return nil, errors.New("ops: a nil engine")
		}
		o.byKind[e.Kind()] = e
	}
	return o, nil
}

// Runtime is the runtime Ops was made with.
func (o *Ops) Runtime() *toolkit.Runtime { return o.rt }

// Config is the configuration service Ops reads.
func (o *Ops) Config() *config.Service { return o.cfg }

// Invocation is one call of an operation: who made it, what it may write,
// and where it is told what happens while it runs. The zero value may not
// write, asks nothing and is told nothing.
type Invocation struct {
	// CommandLine is the call as the caller made it. The agent shows it to
	// a person asked to approve a login, as the caller's own words.
	CommandLine string
	// Via says what made the call when that was not a person at a shell
	// ("an MCP client, through siphon mcp").
	Via string
	// AllowWrites lets the call write to databases. Without it a query runs
	// read-only, and a transfer or a restore is refused unless it is a dry
	// run. A backup only writes a new directory and is always allowed.
	AllowWrites bool
	// NamesOnly refuses a reference that is not a configured connection: a
	// URL, and an SSH host or password variable given from outside.
	NamesOnly bool
	// Interactive: a person is at a terminal. Only then may ssh prompt.
	Interactive bool
	// AskSecret reads a passphrase or a password from a person at a
	// terminal, and from nothing else. Nil means none can be asked
	// (ErrNoTerminal).
	AskSecret func(prompt string) ([]byte, error)
	// OnWait is told each time a request to the agent starts to wait, and
	// once more when it has its answer after waiting.
	OnWait func(Wait)
	// OnEvent is told how a running operation's steps go.
	OnEvent func(engine.Event)
}

// purpose says what a login is for, as the agent shows a person: what the
// library says it is for, and the call that asked.
func (inv Invocation) purpose(need engine.Need) string {
	parts := []string{}
	if need.Purpose != "" {
		parts = append(parts, need.Purpose)
	}
	if inv.CommandLine != "" {
		parts = append(parts, "by "+inv.CommandLine)
	}
	if inv.Via != "" {
		parts = append(parts, "("+inv.Via+")")
	}
	s := strings.Join(parts, " ")
	if r := []rune(s); len(r) > maxPurpose {
		s = string(r[:maxPurpose-1]) + "…"
	}
	return s
}

const maxPurpose = 400

// Wait is where a request to the agent stands while it waits.
type Wait struct {
	// Entry is the vault entry asked for.
	Entry string `json:"entry"`
	// For is what it waits for: WaitUnlock or WaitApproval, or WaitDone
	// once it has its answer.
	For WaitFor `json:"for"`
	// Until is when the agent gives up; no answer is a no.
	Until time.Time `json:"until,omitzero"`
	// Err is the refusal, when For is WaitDone and the request failed.
	Err error `json:"-"`
}

// WaitFor is what a request to the agent waits for.
type WaitFor string

const (
	// WaitUnlock: the agent is locked; siphon agent unlock unlocks it.
	WaitUnlock WaitFor = WaitFor(agent.WaitingUnlock)
	// WaitApproval: a person is asked, in the agent's dialog or terminal.
	WaitApproval WaitFor = WaitFor(agent.WaitingApproval)
	// WaitDone: the request has its answer.
	WaitDone WaitFor = "done"
)

// call is what one operation call uses: the configuration as it is now,
// a resolver over it, and a client whose connector is the call's own.
type call struct {
	o        *Ops
	inv      Invocation
	cfg      *config.Config
	resolver *config.Resolver
	root     string // the backup directory
}

// begin reads the configuration for a call.
func (o *Ops) begin(inv Invocation) (*call, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.cfg.ResetCache()
	cfg, err := o.cfg.Config(true)
	if err != nil {
		return nil, err
	}
	home, _ := o.rt.GetHome()
	r := &config.Resolver{Config: cfg, Getenv: o.rt.Env().Get, Home: home, Root: o.cfg.Paths.Root}
	return &call{o: o, inv: inv, cfg: cfg, resolver: r, root: o.cfg.BackupRoot(cfg)}, nil
}

// client returns a library client whose connector picks, per target, the
// direct connector or the agent's.
func (c *call) client() (*siphon.Client, error) {
	return siphon.New(siphon.Options{
		Runtime: c.o.rt, Engines: c.o.engines, Connector: c.connector(), LookPath: c.o.lookPath,
	})
}

func (c *call) connector() engine.Connector {
	if c.o.connect != nil {
		return c.o.connect
	}
	hopper := c.o.hopper
	if hopper == nil {
		topts := transport.Options{Interactive: c.inv.Interactive}
		if c.inv.Interactive && c.inv.AskSecret != nil {
			ask := c.inv.AskSecret
			topts.Passphrase = func(file string) (string, error) {
				b, err := ask(fmt.Sprintf("Passphrase for key %s: ", file))
				return string(b), err
			}
		}
		hopper = transport.New(c.o.rt, topts)
	}
	return &connector{
		direct: connect.Direct(c.o.rt, hopper),
		agent:  &agentConnector{sessions: c.o.agentSessions(), inv: c.inv},
	}
}

// agentSessions is the agent the call asks for sessions.
func (o *Ops) agentSessions() Sessions {
	if o.sessions != nil {
		return o.sessions
	}
	return lazySessions{o: o}
}

// lazySessions finds the agent's socket when a session is asked for, so a
// call that needs none never looks.
type lazySessions struct{ o *Ops }

func (l lazySessions) Session(ctx context.Context, req agent.SessionRequest, onState func(agent.State)) (AgentSession, error) {
	socket, err := l.o.AgentSocket()
	if err != nil {
		return nil, err
	}
	return ClientSessions(agent.NewClient(socket)).Session(ctx, req, onState)
}

// AgentSocket is the agent's socket: EnvAgentSocket, or agent/agent.sock
// in siphon's state directory, as a host path.
func (o *Ops) AgentSocket() (string, error) {
	if path := o.rt.Get(EnvAgentSocket); path != "" {
		return path, nil
	}
	return o.rt.HostPath(filepath.Join(o.cfg.Paths.StateRoot, "agent", "agent.sock"))
}

// VaultPath is the vault's file, as the runtime reads it: EnvVault, or
// vault in siphon's data directory.
func (o *Ops) VaultPath() string {
	if path := o.rt.Get(EnvVault); path != "" {
		return path
	}
	return filepath.Join(o.cfg.Paths.DataRoot, "vault")
}

// engine returns the engine of kind k.
func (o *Ops) engine(k engine.Kind) (engine.Engine, error) {
	e, ok := o.byKind[k]
	if !ok {
		return nil, fmt.Errorf("%w: %q", siphon.ErrUnknownEngine, k)
	}
	return e, nil
}
