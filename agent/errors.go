package agent

import (
	"errors"
	"fmt"
)

// Code says why the agent refused, for a program to act on.
type Code string

// The codes of [Error].
const (
	// CodeRefused: the person said no.
	CodeRefused Code = "refused"
	// CodeTimeout: nobody unlocked the agent or answered within the wait.
	// No answer is a no.
	CodeTimeout Code = "timeout"
	// CodeNoEntry: the vault has no such entry.
	CodeNoEntry Code = "no-entry"
	// CodeNoVault: there is no vault file.
	CodeNoVault Code = "no-vault"
	// CodeWrongPassphrase: the passphrase does not open the vault.
	CodeWrongPassphrase Code = "wrong-passphrase"
	// CodeNobodyToAsk: the entry needs a yes and the agent has no way to ask.
	CodeNobodyToAsk Code = "nobody-to-ask"
	// CodeLocked: the agent was locked, or locked itself, while the request
	// was served.
	CodeLocked Code = "locked"
	// CodeNotBound: the request's target is not the address the entry is
	// bound to.
	CodeNotBound Code = "not-bound"
	// CodeUnreachable: the bound address could not be reached.
	CodeUnreachable Code = "unreachable"
	// CodeBadRequest: the request is not one the agent reads.
	CodeBadRequest Code = "bad-request"
	// CodeStopping: the agent is stopping.
	CodeStopping Code = "stopping"
	// CodeInternal: anything else.
	CodeInternal Code = "internal"
)

// Error is a refusal of the agent, with a code a program can act on. It is
// what [Client] returns for anything the agent answered with an error.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// Is matches another *Error with the same code, so errors.Is(err,
// &Error{Code: CodeRefused}) asks for a refusal.
func (e *Error) Is(target error) bool {
	var t *Error
	return errors.As(target, &t) && t.Code == e.Code && (t.Message == "" || t.Message == e.Message)
}

func fail(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// asError is err as an *Error, CodeInternal when it is not one.
func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Message: err.Error()}
}

// ErrNotRunning means no agent answers on the socket.
var ErrNotRunning = errors.New("no agent is running")
