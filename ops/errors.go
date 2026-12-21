package ops

import (
	"context"
	"errors"
	"io/fs"
	"reflect"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/agent"
	"github.com/jlrickert/siphon/archive"
	"github.com/jlrickert/siphon/config"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/secret"
	"github.com/jlrickert/siphon/transport"
)

// The errors ops itself gives. Every error an operation returns is an
// *Error, which wraps them and the library's.
var (
	// ErrWritesNotAllowed: the call may not write (Invocation.AllowWrites),
	// and the operation would.
	ErrWritesNotAllowed = errors.New("writes are not allowed")
	// ErrNoTerminal: a passphrase or password is read only from a person at
	// a terminal, and there is none.
	ErrNoTerminal = errors.New("this reads from a terminal, and there is none")
	// ErrNotAConnection: the call takes configured connections only
	// (Invocation.NamesOnly).
	ErrNotAConnection = errors.New("only a configured connection may be named")
	// ErrSomeFailed: some of the connections tested failed.
	ErrSomeFailed = errors.New("connections failed")
	// ErrNoSuchProfile: a transfer profile the configuration does not have.
	ErrNoSuchProfile = errors.New("no such transfer profile")
	// ErrNoSuchEntry: the vault has no such entry.
	ErrNoSuchEntry = errors.New("the vault has no such entry")
	// ErrNoVault: there is no vault file.
	ErrNoVault = errors.New("there is no vault")
)

// Code names the kind of an error, for a program to act on.
type Code string

// The codes of an *Error.
const (
	CodeInvalid          Code = "invalid-request"
	CodeConfig           Code = "config"
	CodeNoConnection     Code = "no-such-connection"
	CodeNotAConnection   Code = "not-a-connection"
	CodeNoProfile        Code = "no-such-profile"
	CodeNoGroup          Code = "no-such-group"
	CodeUnknownEngine    Code = "unknown-engine"
	CodeUnsupported      Code = "unsupported"
	CodeNoDatabase       Code = "no-database"
	CodeNoSuchDatabase   Code = "no-such-database"
	CodeDatabaseNotAllow Code = "database-not-allowed"
	CodeReadOnly         Code = "read-only"
	CodeWritesNotAllowed Code = "writes-not-allowed"
	CodeSameDatabase     Code = "same-database"
	CodeNoSuchObject     Code = "no-such-object"
	CodeNotEmpty         Code = "not-empty"
	CodeRestoreWhole     Code = "restore-whole"
	CodeTransferFailed   Code = "transfer-failed"
	CodeBackupFailed     Code = "backup-failed"
	CodeRestoreFailed    Code = "restore-failed"
	CodeBackupExists     Code = "backup-exists"
	CodeNoSuchBackup     Code = "no-such-backup"
	CodeNotBackup        Code = "not-a-backup"
	CodeCorrupt          Code = "corrupt"
	CodeToolNotFound     Code = "tool-not-found"
	CodeSomeFailed       Code = "connections-failed"
	CodeNoTerminal       Code = "no-terminal"
	CodeNoVault          Code = "no-vault"
	CodeNoEntry          Code = "no-such-entry"
	CodeWrongPassphrase  Code = "wrong-passphrase"
	CodeNeedsAgent       Code = "needs-agent"
	CodeAgentNotRunning  Code = "agent-not-running"
	CodeSSH              Code = "ssh"
	CodePasswordCommand  Code = "password-command"
	CodeNotFound         Code = "not-found"
	CodeCanceled         Code = "canceled"
	CodeInternal         Code = "error"
	codeAgentPrefix      Code = "agent-"
	CodeJobUsed          Code = "job-used"
	CodeExists           Code = "exists"
	CodePasswordEnvUnset Code = "password-env-unset"
	CodeNoDefault        Code = "no-default-connection"
	CodeAgentRefused     Code = codeAgentPrefix + Code(agent.CodeRefused)
	CodeAgentTimeout     Code = codeAgentPrefix + Code(agent.CodeTimeout)
	CodeAgentNotBound    Code = codeAgentPrefix + Code(agent.CodeNotBound)
	CodeAgentNobodyToAsk Code = codeAgentPrefix + Code(agent.CodeNobodyToAsk)
	CodeAgentLocked      Code = codeAgentPrefix + Code(agent.CodeLocked)
	CodeAgentUnreachable Code = codeAgentPrefix + Code(agent.CodeUnreachable)
	CodeAgentNoEntry     Code = codeAgentPrefix + Code(agent.CodeNoEntry)
	CodeAgentNoVault     Code = codeAgentPrefix + Code(agent.CodeNoVault)
	CodeAgentBadPassword Code = codeAgentPrefix + Code(agent.CodeWrongPassphrase)
	CodeAgentStopping    Code = codeAgentPrefix + Code(agent.CodeStopping)
	CodeAgentBadRequest  Code = codeAgentPrefix + Code(agent.CodeBadRequest)
	CodeAgentInternal    Code = codeAgentPrefix + Code(agent.CodeInternal)
)

// Error is the error of an operation: its code, the operation, and what a
// person reads.
type Error struct {
	Code    Code   `json:"code"`
	Op      string `json:"op"`
	Message string `json:"message"`
	err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.err }

// wrap makes err the *Error of op, classified. It is nil for nil.
func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	var already *Error
	if errors.As(err, &already) {
		return err
	}
	return &Error{Code: CodeOf(err), Op: op, Message: err.Error(), err: err}
}

// codes classifies errors by what they wrap, most specific first.
var codes = []struct {
	err  error
	code Code
}{
	{ErrWritesNotAllowed, CodeWritesNotAllowed},
	{ErrNoTerminal, CodeNoTerminal},
	{ErrNotAConnection, CodeNotAConnection},
	{ErrSomeFailed, CodeSomeFailed},
	{ErrNoSuchProfile, CodeNoProfile},
	{ErrNoSuchEntry, CodeNoEntry},
	{ErrNoVault, CodeNoVault},
	{siphon.ErrTransferFailed, CodeTransferFailed},
	{siphon.ErrBackupFailed, CodeBackupFailed},
	{siphon.ErrRestoreFailed, CodeRestoreFailed},
	{siphon.ErrUnknownEngine, CodeUnknownEngine},
	{siphon.ErrInvalidRequest, CodeInvalid},
	{siphon.ErrNoDatabase, CodeNoDatabase},
	{siphon.ErrNoSuchDatabase, CodeNoSuchDatabase},
	{siphon.ErrDatabaseNotAllowed, CodeDatabaseNotAllow},
	{siphon.ErrReadOnly, CodeReadOnly},
	{siphon.ErrSameDatabase, CodeSameDatabase},
	{siphon.ErrNoSuchObject, CodeNoSuchObject},
	{siphon.ErrJobUsed, CodeJobUsed},
	{siphon.ErrBackupExists, CodeBackupExists},
	{archive.ErrExists, CodeBackupExists},
	{siphon.ErrNotEmpty, CodeNotEmpty},
	{siphon.ErrRestoreWhole, CodeRestoreWhole},
	{siphon.ErrNotBackup, CodeNotBackup},
	{siphon.ErrCorrupt, CodeCorrupt},
	{siphon.ErrToolNotFound, CodeToolNotFound},
	{engine.ErrUnsupported, CodeUnsupported},
	{config.ErrConnectionNotFound, CodeNoConnection},
	{config.ErrNoDefaultConnection, CodeNoDefault},
	{config.ErrUnknownEngine, CodeUnknownEngine},
	{config.ErrDatabaseNotAllowed, CodeDatabaseNotAllow},
	{config.ErrPasswordEnvUnset, CodePasswordEnvUnset},
	{config.ErrNoSuchGroup, CodeNoGroup},
	{config.ErrNoSuchBackup, CodeNoSuchBackup},
	{connect.ErrNeedsAgent, CodeNeedsAgent},
	{connect.ErrPasswordCommand, CodePasswordCommand},
	{agent.ErrNotRunning, CodeAgentNotRunning},
	{secret.ErrWrongPassphrase, CodeWrongPassphrase},
	{transport.ErrHostKey, CodeSSH},
	{transport.ErrSSHLogin, CodeSSH},
	{transport.ErrRefused, CodeSSH},
	{transport.ErrNeedsSSHProgram, CodeSSH},
	{transport.ErrNoSSHProgram, CodeSSH},
	{fs.ErrNotExist, CodeNotFound},
	{fs.ErrExist, CodeExists},
}

// CodeOf classifies err.
func CodeOf(err error) Code {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	var agentErr *agent.Error
	if errors.As(err, &agentErr) {
		return codeAgentPrefix + Code(agentErr.Code)
	}
	var cfgErr *config.Error
	if errors.As(err, &cfgErr) {
		return CodeConfig
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return CodeCanceled
	}
	return CodeInternal
}

// EnvelopeVersion is the version of the JSON envelope. It changes when a
// result or an error changes in a way a program reading it would notice.
const EnvelopeVersion = 1

// Envelope is how every result and error is written as JSON: which
// operation, whether it succeeded, what it returned (also when it failed
// after doing something), and the error.
type Envelope struct {
	Version int    `json:"siphon"`
	Op      string `json:"op"`
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// NewEnvelope puts the result and error of op in an envelope. A result
// that is a nil pointer is left out.
func NewEnvelope(op string, result any, err error) Envelope {
	env := Envelope{Version: EnvelopeVersion, Op: op, OK: err == nil}
	if result != nil {
		v := reflect.ValueOf(result)
		nilValue := (v.Kind() == reflect.Pointer || v.Kind() == reflect.Slice) && v.IsNil()
		if !nilValue {
			env.Result = result
		}
	}
	if err != nil {
		var e *Error
		if !errors.As(wrap(op, err), &e) {
			e = &Error{Code: CodeInternal, Op: op, Message: err.Error()}
		}
		env.Error = e
	}
	return env
}

// errInvalid is a request that says something impossible.
var errInvalid = siphon.ErrInvalidRequest
