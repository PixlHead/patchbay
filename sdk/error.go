package sdk

import (
	"errors"
	"fmt"
	"regexp"
)

// Error is why a step failed. The three fields are what the engine stores.
type Error struct {
	Code      string `json:"code"`      // for workflows to test, such as "unreachable"
	Message   string `json:"message"`   // for people
	Retryable bool   `json:"retryable"` // whether trying again could help

	cause error
}

// Error returns the message.
func (e *Error) Error() string { return e.Message }

// Unwrap returns the error that Fail or Retry was given with %w.
func (e *Error) Unwrap() error { return e.cause }

// Fail makes an error that trying again would not solve, such as a refused password.
// The code is in lower case with underscores. The format is that of fmt.Errorf.
func Fail(code, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return &Error{Code: code, Message: err.Error(), cause: err}
}

// Retry makes an error that may go away, such as a lost connection. It describes the
// error only: whether the step runs again is up to the engine.
func Retry(code, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return &Error{Code: code, Message: err.Error(), Retryable: true, cause: err}
}

// The codes that Node.Run uses itself.
const (
	codeNodeError     = "node_error"
	codePanic         = "panic"
	codeBadParams     = "bad_params"
	codeBadOutput     = "bad_output"
	codeBadCredential = "bad_credential"
)

// engineCodes are the codes that a node may not use.
var engineCodes = map[string]bool{
	codeNodeError: true, codePanic: true, codeBadParams: true, codeBadOutput: true, codeBadCredential: true,
	"timeout": true, "worker_lost": true, "denied": true, "timed_out": true,
	"bad_expression": true, "unknown_node": true, "too_many_items": true, "exhausted": true,
	"concurrency_limit": true, "bad_input": true, "cannot_start": true, // of a run that never began
}

var codeForm = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// fromNode turns what a node returned into the error to store. An error without a code
// is not retried, because nobody said that it is safe to.
func fromNode(err error) *Error {
	e, ok := errors.AsType[*Error](err)
	switch {
	case ok && e == nil:
		// Go sees an error here, though the node meant none. What it did is not known, so
		// this is no success.
		return &Error{Code: codeNodeError, Message: "the node returned a nil *sdk.Error as its error: it must return a plain nil"}
	case !ok:
		return &Error{Code: codeNodeError, Message: err.Error(), cause: err}
	case engineCodes[e.Code]:
		return &Error{Code: codeNodeError, Message: fmt.Sprintf("%v (the node used the code %q, which is the engine's)", err, e.Code), cause: err}
	case !codeForm.MatchString(e.Code):
		return &Error{Code: codeNodeError, Message: fmt.Sprintf("%v (the node used the code %q, which is malformed)", err, e.Code), cause: err}
	}
	// The node may have wrapped its own error to say more.
	return &Error{Code: e.Code, Message: err.Error(), Retryable: e.Retryable, cause: err}
}
