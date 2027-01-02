package ops

import (
	"context"
	"errors"
	"io/fs"
	"reflect"

	"github.com/jlrickert/siphon"
	"github.com/jlrickert/siphon/connect"
	"github.com/jlrickert/siphon/engine"
	"github.com/jlrickert/siphon/internal/config"
	"github.com/jlrickert/siphon/internal/ssh"
)

// Code names the kind of an error, for a program to act on.
type Code string

// The codes of an *Error.
const (
	CodeInvalid            Code = "invalid-request"
	CodeConfig             Code = "config"
	CodeEditConflict       Code = "edit-conflict"
	CodeNoConnection       Code = "no-such-connection"
	CodeNoDefault          Code = "no-default-connection"
	CodeNoProfile          Code = "no-such-profile"
	CodeNoGroup            Code = "no-such-group"
	CodeUnknownEngine      Code = "unknown-engine"
	CodeUnsupported        Code = "unsupported"
	CodeNoDatabase         Code = "no-database"
	CodeNoSuchDatabase     Code = "no-such-database"
	CodeDatabaseNotAllowed Code = "database-not-allowed"
	CodeReadOnly           Code = "read-only"
	CodeSameDatabase       Code = "same-database"
	CodeDestinationChanged Code = "destination-changed"
	CodePartLeftOut        Code = "part-left-out"
	CodeCodeHidden         Code = "code-hidden"
	CodeWouldRefuse        Code = "would-refuse"
	CodeNoSuchObject       Code = "no-such-object"
	CodeNotEmpty           Code = "not-empty"
	CodeRestoreWhole       Code = "restore-whole"
	CodeTransferFailed     Code = "transfer-failed"
	CodeBackupFailed       Code = "backup-failed"
	CodeRestoreFailed      Code = "restore-failed"
	CodeBackupExists       Code = "backup-exists"
	CodeNoSuchBackup       Code = "no-such-backup"
	CodeNotBackup          Code = "not-a-backup"
	CodeCorrupt            Code = "corrupt"
	CodeNeedsKey           Code = "needs-key"
	CodeWrongKey           Code = "wrong-key"
	CodeNoIdentity         Code = "no-identity"
	CodeToolNotFound       Code = "tool-not-found"
	CodeSomeFailed         Code = "connections-failed"
	CodeSSH                Code = "ssh"
	CodePasswordCommand    Code = "password-command"
	CodePasswordEnvUnset   Code = "password-env-unset"
	CodeNotFound           Code = "not-found"
	CodeExists             Code = "exists"
	CodeCanceled           Code = "canceled"
	CodeInternal           Code = "error"
)

// codes classifies errors by what they wrap, most specific first.
var codes = []struct {
	err  error
	code Code
}{
	{ErrSomeFailed, CodeSomeFailed},
	{ErrNoSuchProfile, CodeNoProfile},
	{ErrNoSuchBackup, CodeNoSuchBackup},
	{ErrEditConflict, CodeEditConflict},
	{siphon.ErrTransferFailed, CodeTransferFailed},
	{siphon.ErrBackupFailed, CodeBackupFailed},
	{siphon.ErrRestoreFailed, CodeRestoreFailed},
	{siphon.ErrUnknownEngine, CodeUnknownEngine},
	{siphon.ErrInvalidRequest, CodeInvalid},
	{siphon.ErrNoDatabase, CodeNoDatabase},
	{siphon.ErrNoSuchDatabase, CodeNoSuchDatabase},
	{siphon.ErrDatabaseNotAllowed, CodeDatabaseNotAllowed},
	{siphon.ErrReadOnly, CodeReadOnly},
	{siphon.ErrSameDatabase, CodeSameDatabase},
	{siphon.ErrDestinationChanged, CodeDestinationChanged},
	{siphon.ErrPartLeftOut, CodePartLeftOut},
	{siphon.ErrCodeHidden, CodeCodeHidden},
	{siphon.ErrWouldRefuse, CodeWouldRefuse},
	{siphon.ErrNoSuchObject, CodeNoSuchObject},
	{siphon.ErrBackupExists, CodeBackupExists},
	{siphon.ErrNotEmpty, CodeNotEmpty},
	{siphon.ErrRestoreWhole, CodeRestoreWhole},
	{siphon.ErrNotBackup, CodeNotBackup},
	{ErrNoIdentity, CodeNoIdentity},
	{siphon.ErrNeedsKey, CodeNeedsKey},
	{siphon.ErrWrongKey, CodeWrongKey},
	{siphon.ErrCorrupt, CodeCorrupt},
	{siphon.ErrToolNotFound, CodeToolNotFound},
	{engine.ErrUnsupported, CodeUnsupported},
	{config.ErrConnectionNotFound, CodeNoConnection},
	{config.ErrNoDefaultConnection, CodeNoDefault},
	{config.ErrUnknownEngine, CodeUnknownEngine},
	{config.ErrDatabaseNotAllowed, CodeDatabaseNotAllowed},
	{config.ErrPasswordEnvUnset, CodePasswordEnvUnset},
	{config.ErrNoSuchGroup, CodeNoGroup},
	{connect.ErrPasswordCommand, CodePasswordCommand},
	{connect.ErrSSH, CodeSSH},
	{ssh.ErrClosed, CodeSSH},
	{context.Canceled, CodeCanceled},
	{context.DeadlineExceeded, CodeCanceled},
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
	var cfgErr *config.Error
	if errors.As(err, &cfgErr) {
		return CodeConfig
	}
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return CodeInternal
}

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

// newError is err as the *Error of op, or the *Error it is already.
func newError(op string, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeOf(err), Op: op, Message: err.Error(), err: err}
}

// classify makes what an operation returns its *Error. Every operation defers
// it.
func classify(op string, err *error) {
	if *err != nil {
		*err = newError(op, *err)
	}
}

// EnvelopeVersion is the version of the JSON envelope. It changes when a
// result or an error changes in a way a program reading it would notice.
const EnvelopeVersion = 1

// Envelope is how every result and error is written as JSON: which operation,
// whether it succeeded, what it returned (also when it failed after doing
// something), and the error.
type Envelope struct {
	Version int    `json:"siphon"`
	Op      string `json:"op"`
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Error   *Error `json:"error,omitempty"`
}

// NewEnvelope puts the result and error of op in an envelope. A result that is
// a nil pointer is left out.
func NewEnvelope(op string, result any, err error) Envelope {
	env := Envelope{Version: EnvelopeVersion, Op: op, OK: err == nil}
	if v := reflect.ValueOf(result); v.IsValid() && (v.Kind() != reflect.Pointer || !v.IsNil()) {
		env.Result = result
	}
	if err != nil {
		env.Error = newError(op, err)
	}
	return env
}
