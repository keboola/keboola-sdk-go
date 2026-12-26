package authz

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

// The text of an Error is what a service logs: every part it has, and no other.
func TestError_Text(t *testing.T) {
	t.Parallel()

	cases := []struct {
		err  *Error
		text string
	}{
		{&Error{}, ""},
		{unavailable("a reason"), "authorization check unavailable: a reason"},
		{&Error{Status: 503}, "status 503"},
		{&Error{Code: "a.code"}, "code a.code"},
		{&Error{ExceptionID: "id-1"}, "exceptionId id-1"},
		{
			&Error{
				kind: ErrUnavailable, reason: "a reason", Status: 400, Code: "a.code", ExceptionID: "id-1",
				cause: errors.New("a cause"),
			},
			"authorization check unavailable: a reason: status 400: code a.code: exceptionId id-1: a cause",
		},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.text, tc.err.Error())
	}
}
