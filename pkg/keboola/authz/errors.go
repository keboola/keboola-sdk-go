package authz

import (
	"errors"
	"strconv"
	"strings"
)

var (
	// ErrUnavailable means there is no answer. The service answers HTTP 503.
	ErrUnavailable = errors.New("authorization check unavailable")
	// ErrSubjectInvalid means the credential of the user is unknown, expired or
	// revoked. The service answers HTTP 401.
	ErrSubjectInvalid = errors.New("credential is not accepted")
)

// codeSubjectInvalid is the only error of Connection which is about the user.
const codeSubjectInvalid = "authz.subjectInvalid"

// Error describes a check which gave no decision. It matches ErrUnavailable or
// ErrSubjectInvalid with errors.Is.
//
// It never carries the body of an answer of Connection.
type Error struct {
	// Status is the HTTP status of the answer, 0 if there was none.
	Status int
	// Code and ExceptionID come from the error body of Connection.
	Code        string
	ExceptionID string

	kind   error
	reason string
	cause  error
}

// Error implements the error interface.
func (e *Error) Error() string {
	var parts []string
	if e.kind != nil {
		parts = append(parts, e.kind.Error())
	}
	if e.reason != "" {
		parts = append(parts, e.reason)
	}
	if e.Status != 0 {
		parts = append(parts, "status "+strconv.Itoa(e.Status))
	}
	if e.Code != "" {
		parts = append(parts, "code "+e.Code)
	}
	if e.ExceptionID != "" {
		parts = append(parts, "exceptionId "+e.ExceptionID)
	}
	if e.cause != nil {
		parts = append(parts, e.cause.Error())
	}

	return strings.Join(parts, ": ")
}

// Unwrap returns the kind of the error and, for a failure of the transport, its cause.
func (e *Error) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.kind, e.cause} {
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

func unavailable(reason string) *Error {
	return &Error{kind: ErrUnavailable, reason: reason}
}
