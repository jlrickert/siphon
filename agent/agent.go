// Package agent is siphon's password agent. Like ssh-agent, it is unlocked
// once and then logs in for the commands that ask: it holds the vault open,
// and for a request it serves a unix socket whose every connection it has
// logged in to the database itself. The process that asked uses the socket
// and never sees a password; passwords are decrypted only in the agent's
// memory.
//
// The agent is made of parts that each do one thing:
//
//   - [Keyring]: the vault, unlocked with the passphrase or a key, locked,
//     and read again when its file changes.
//   - [Decide]: the policy, a pure function of the entry.
//   - a queue of the requests waiting, each in a typed [State];
//   - an approver (cli-toolkit's broker.Approver), which asks a person:
//     [DefaultApprover] is a dialog on a Mac and the agent's terminal;
//     tests give their own;
//   - sessions: a socket per request, in a new private directory, served by
//     the login package;
//   - the audit log: every request and its outcome, never a password.
//
// It answers on one socket made with broker.Listen, so only its user can
// reach it ([Agent.Serve]); [Client] is the other side.
//
// What it protects: a password leaves the agent's memory only as a login
// proof sent to the address its entry is bound to, so an entry cannot be
// pointed at another server, and an entry that asks is never used without a
// yes. What it does not: every program of the user can reach the socket,
// an AI included, so an entry that does not ask is used for any of them;
// and a session's socket gives whoever reaches it what the database user
// may do, until the session ends.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"time"

	"github.com/jlrickert/cli-toolkit/broker"
	"github.com/jlrickert/cli-toolkit/clock"
	"github.com/jlrickert/cli-toolkit/toolkit"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
)

// DefaultWait is how long a request waits when Options.Wait is zero.
const DefaultWait = 2 * time.Minute

// Options configure an agent.
type Options struct {
	Runtime *toolkit.Runtime
	// Vault is the vault's path, as the runtime reads it.
	Vault string
	// Socket is the path of the socket the agent answers on (Serve).
	Socket string
	// Approver asks a person about the entries that need a yes. Nil asks
	// nobody, and such entries are refused.
	Approver broker.Approver
	// Hopper opens the SSH hops of entries bound through an SSH host. Nil
	// reaches only entries bound directly.
	Hopper engine.Hopper
	// Wait is how long a request may wait for the agent to be unlocked and
	// then for an answer. No answer is a no. Zero is DefaultWait.
	Wait time.Duration
	// Clock times requests; nil is the runtime's.
	Clock clock.SchedulingClock
	// Logger receives the audit log; nil is the runtime's.
	Logger *slog.Logger
	// SessionDir is where each session's private directory is made; empty
	// is /tmp (a socket's path is short, and the system's temporary
	// directory may not be).
	SessionDir string
}

// Agent holds the vault. It starts locked.
type Agent struct {
	opts      Options
	clock     clock.SchedulingClock
	keyring   *Keyring
	queue     *queue
	approvals *approvals
	audit     *audit

	mu sync.Mutex
	// remembered holds, per entry and binding, the channel of the unlock
	// under which a yes was given for an entry that asks once.
	remembered map[string]<-chan struct{}
	sessions   map[string]*session
	// stopping is closed when the agent stops.
	stopping chan struct{}
	stopOnce sync.Once
}

// New returns a locked agent.
func New(opts Options) (*Agent, error) {
	if opts.Runtime == nil {
		return nil, errors.New("agent: a runtime is required")
	}
	if opts.Vault == "" {
		return nil, errors.New("agent: no vault named")
	}
	if opts.Wait <= 0 {
		opts.Wait = DefaultWait
	}
	if opts.Clock == nil {
		opts.Clock = opts.Runtime.SchedulingClock()
	}
	if opts.Logger == nil {
		opts.Logger = opts.Runtime.Logger()
	}
	if opts.SessionDir == "" {
		opts.SessionDir = "/tmp"
		if runtime.GOOS == "windows" {
			opts.SessionDir = os.TempDir()
		}
	}
	return &Agent{
		opts:       opts,
		clock:      opts.Clock,
		keyring:    NewKeyring(opts.Runtime, opts.Vault),
		queue:      newQueue(),
		approvals:  newApprovals(opts.Approver),
		audit:      &audit{log: opts.Logger},
		remembered: map[string]<-chan struct{}{},
		sessions:   map[string]*session{},
		stopping:   make(chan struct{}),
	}, nil
}

// Keyring is the agent's keyring.
func (a *Agent) Keyring() *Keyring { return a.keyring }

// Unlock opens the vault with passphrase.
func (a *Agent) Unlock(passphrase []byte) error {
	if err := a.keyring.Unlock(passphrase); err != nil {
		return err
	}
	a.audit.write(Record{At: a.clock.Now(), Event: eventUnlocked})
	return nil
}

// Lock forgets the key and every password, ends every session, refuses
// what is waiting for an answer, and forgets every yes remembered.
func (a *Agent) Lock() {
	if a.keyring.Lock() {
		a.audit.write(Record{At: a.clock.Now(), Event: eventLocked})
	}
}

// Stop locks the agent and makes Serve return.
func (a *Agent) Stop() {
	a.stopOnce.Do(func() { close(a.stopping) })
	a.Lock()
}

// Status is what the agent says about itself. It holds no password.
type Status struct {
	Locked bool   `json:"locked"`
	Vault  string `json:"vault"`
	// Entries are listed only while the agent is unlocked.
	Entries  []EntryInfo   `json:"entries,omitempty"`
	Pending  []Pending     `json:"pending"`
	Sessions []SessionInfo `json:"sessions"`
	// Recent are the last outcomes, newest first.
	Recent []Record `json:"recent"`
}

// EntryInfo is an entry as the status shows it.
type EntryInfo struct {
	Name   string         `json:"name"`
	Bound  secret.Binding `json:"bound"`
	Policy secret.Policy  `json:"policy"`
}

// SessionInfo is a session being served.
type SessionInfo struct {
	ID       string    `json:"id"`
	Entry    string    `json:"entry"`
	Bound    string    `json:"bound"`
	Database string    `json:"database,omitempty"`
	Caller   Caller    `json:"caller"`
	Since    time.Time `json:"since"`
}

// Status reports the agent's state.
func (a *Agent) Status() Status {
	s := Status{Vault: a.opts.Vault, Pending: a.queue.list(), Recent: a.audit.last(), Sessions: []SessionInfo{}}
	infos, _ := a.keyring.Infos()
	s.Locked = a.keyring.Locked()
	for _, info := range infos {
		s.Entries = append(s.Entries, EntryInfo(info))
	}
	a.mu.Lock()
	for _, ss := range a.sessions {
		s.Sessions = append(s.Sessions, ss.info)
	}
	a.mu.Unlock()
	return s
}

// SessionRequest asks for a session: a socket logged in to Target's
// database as the entry's user.
type SessionRequest struct {
	// Entry names the vault's entry.
	Entry string
	// Target is the address the caller means to reach, its port filled in.
	// It must be the address the entry is bound to; the agent then dials
	// the binding, never the target.
	Target engine.Target
	// Database is the database the session is for; empty is the server.
	Database string
	// ToolSocket is the file name of the session's socket (a PostgreSQL
	// client looks for .s.PGSQL.<port>); empty is any name.
	ToolSocket string
	// Purpose is what the caller says the session is for. It is shown to
	// the person asked as the caller's claim, beside what the agent knows.
	Purpose string
}

// request serves one request for a session: it waits to be unlocked,
// checks the binding and the policy, asks when it must, and opens the
// session. onState is told each time the request starts to wait. The
// session lasts until ctx ends, the agent is locked, or it is closed.
func (a *Agent) request(ctx context.Context, req SessionRequest, caller Caller, onState func(State)) (*session, error) {
	if err := checkRequest(req); err != nil {
		return nil, err
	}
	now := a.clock.Now()
	p := Pending{
		ID: newID(), Entry: req.Entry, Database: req.Database, Caller: caller,
		Purpose: plain(req.Purpose), Since: now, Until: now.Add(a.opts.Wait), State: WaitingUnlock,
	}
	a.audit.write(Record{At: now, ID: p.ID, Event: eventRequest, Entry: p.Entry, Database: p.Database, Caller: caller, Purpose: p.Purpose})

	// The wait is timed by the agent's clock; the session itself is not.
	waitCtx, cancelWait := context.WithCancelCause(ctx)
	defer cancelWait(nil)
	timer := a.clock.AfterFunc(a.opts.Wait, func() { cancelWait(errWaitedOut) })
	defer timer.Stop()
	go func() {
		select {
		case <-a.stopping:
			cancelWait(errStopping)
		case <-waitCtx.Done():
		}
	}()

	a.queue.add(p)
	defer a.queue.remove(p.ID)
	ss, bound, outcome, err := a.serve(ctx, waitCtx, &p, req, onState)
	rec := Record{At: a.clock.Now(), ID: p.ID, Event: eventOutcome, Entry: p.Entry, Bound: bound, Database: p.Database, Caller: caller, Purpose: p.Purpose, Outcome: outcome}
	if err != nil {
		rec.Reason = err.Error()
	}
	a.audit.write(rec)
	return ss, err
}

var (
	errWaitedOut = errors.New("waited out")
	errStopping  = fail(CodeStopping, "the agent is stopping")
)

// serve is request's work. It returns the session, the binding as a person
// reads it, and the outcome.
func (a *Agent) serve(ctx, waitCtx context.Context, p *Pending, req SessionRequest, onState func(State)) (*session, string, Outcome, error) {
	waited := func(err error, waitingFor string) (Outcome, error) {
		switch {
		case errors.Is(err, errWaitedOut):
			return OutcomeNotAnswered, fail(CodeTimeout, "%s within %s", waitingFor, a.opts.Wait)
		case errors.Is(err, errStopping):
			return OutcomeFailed, errStopping
		case ctx.Err() != nil:
			return OutcomeGone, fail(CodeInternal, "the caller went away")
		}
		return OutcomeFailed, asError(err)
	}
	tell := func(state WaitingFor) {
		a.queue.set(p.ID, state)
		p.State = state
		if onState != nil {
			onState(State{For: state, Until: p.Until})
		}
	}

	if a.keyring.Locked() {
		tell(WaitingUnlock)
	}
	var (
		e    secret.Entry
		lost <-chan struct{}
	)
	for {
		if err := a.keyring.WaitUnlocked(waitCtx); err != nil {
			outcome, err := waited(err, "the agent is locked, and was not unlocked")
			return nil, "", outcome, err
		}
		var err error
		e, lost, err = a.keyring.Entry(req.Entry)
		if err == errIsLocked { //nolint:errorlint // the keyring's own value
			continue // locked between the two: wait again
		}
		if err != nil {
			return nil, "", OutcomeFailed, err
		}
		break
	}
	defer func() { clear(e.Password) }()
	bound := e.Bound.String()

	if !e.Bound.Matches(req.Target) {
		return nil, bound, OutcomeRefused, notBound(req, e.Bound)
	}

	key := req.Entry + "\x00" + bound
	decision := Decide(e, a.isRemembered(key))
	outcome := OutcomeAllowed
	switch decision {
	case Remembered:
		outcome = OutcomeRemembered
	case Ask:
		outcome = OutcomeApproved
		tell(WaitingApproval)
		askCtx, cancelAsk := context.WithCancelCause(waitCtx)
		go func() {
			select {
			case <-lost:
				cancelAsk(fail(CodeLocked, "the agent was locked while asking"))
			case <-askCtx.Done():
			}
		}()
		ok, err := a.approvals.ask(askCtx, prompt(*p, e))
		cause := context.Cause(askCtx)
		cancelAsk(nil)
		switch {
		case errors.Is(err, broker.ErrUnavailable):
			return nil, bound, OutcomeRefused, fail(CodeNobodyToAsk,
				"the entry %s needs a yes, and the agent has nobody to ask: start it where it can show a dialog or ask at its terminal", req.Entry)
		case cause != nil:
			var ae *Error
			if errors.As(cause, &ae) && ae.Code == CodeLocked {
				return nil, bound, OutcomeRefused, ae
			}
			outcome, err := waited(cause, "nobody answered")
			return nil, bound, outcome, err
		case err != nil || !ok:
			return nil, bound, OutcomeRefused, fail(CodeRefused, "the use of %s was refused", req.Entry)
		}
		if e.Policy == secret.PolicyOnce {
			a.remember(key, lost)
		}
	}

	select {
	case <-lost:
		return nil, bound, OutcomeFailed, fail(CodeLocked, "the agent was locked")
	default:
	}
	ss, err := a.openSession(ctx, *p, req, e, lost)
	if err != nil {
		return nil, bound, OutcomeFailed, err
	}
	return ss, bound, outcome, nil
}

func (a *Agent) isRemembered(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	lost, ok := a.remembered[key]
	if !ok {
		return false
	}
	select {
	case <-lost:
		delete(a.remembered, key)
		return false
	default:
		return true
	}
}

func (a *Agent) remember(key string, lost <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.remembered[key] = lost
}

// notBound is the refusal of a request whose target is not the entry's
// address, with how to bind the entry again.
func notBound(req SessionRequest, b secret.Binding) error {
	connection := req.Target.Name
	if connection == "" {
		connection = "CONNECTION"
	}
	asked := secret.Binding{
		Kind: req.Target.Kind, Host: req.Target.Address.Host, Port: req.Target.Address.Port, Socket: req.Target.Address.Socket, User: req.Target.User,
		SSH: secret.Route{Host: req.Target.Via.Host, Port: req.Target.Via.Port, User: req.Target.Via.User, ConfigFile: req.Target.Via.ConfigFile},
	}
	return fail(CodeNotBound, "the entry %s is bound to %s, not to %s: siphon secret set %s --for %s binds it again",
		req.Entry, b, asked, req.Entry, connection)
}

// checkRequest refuses a request the agent cannot serve before anything
// waits for it.
func checkRequest(req SessionRequest) error {
	if err := secret.CheckName(req.Entry); err != nil {
		return fail(CodeBadRequest, "%v", err)
	}
	t := req.Target
	switch {
	case !t.Kind.Valid():
		return fail(CodeBadRequest, "%q is not an engine siphon knows", t.Kind)
	case t.Address.Path != "":
		return fail(CodeBadRequest, "%s is a file and takes no password", t.Label())
	case t.Address.Host != "" && t.Address.Port == 0:
		return fail(CodeBadRequest, "the target's port is not filled in")
	case len(req.Database) > 255 || containsNUL(req.Database):
		return fail(CodeBadRequest, "%q cannot name a database", req.Database)
	}
	if err := checkSocketName(req.ToolSocket); err != nil {
		return fail(CodeBadRequest, "%v", err)
	}
	return nil
}

func containsNUL(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}
	return false
}

// Serve listens on Options.Socket, made with broker.Listen so that it is
// the user's alone, and answers there until ctx ends or a client asks the
// agent to stop. It locks the agent before it returns, which ends every
// session.
func (a *Agent) Serve(ctx context.Context) error {
	if a.opts.Socket == "" {
		return errors.New("agent: no socket named")
	}
	l, err := broker.Listen(a.opts.Socket)
	if err != nil {
		return err
	}
	return a.ServeListener(ctx, l)
}

// ServeListener answers on l, as Serve.
func (a *Agent) ServeListener(ctx context.Context, l net.Listener) error {
	srv := &http.Server{
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c)
		},
	}
	errs := make(chan error, 1)
	go func() { errs <- srv.Serve(l) }()
	var err error
	select {
	case <-ctx.Done():
	case <-a.stopping:
	case err = <-errs:
	}
	a.Stop()
	a.waitSessions()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func (a *Agent) waitSessions() {
	a.mu.Lock()
	var done []<-chan struct{}
	for _, s := range a.sessions {
		done = append(done, s.done)
	}
	a.mu.Unlock()
	for _, d := range done {
		<-d
	}
}

type connKey struct{}
