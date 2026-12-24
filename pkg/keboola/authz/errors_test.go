package authz_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestDecide_Errors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		status int
		code   string
		want   error
		calls  int
	}{
		{"validation", 400, "validation.failed", authz.ErrUnavailable, 1},
		{"unknown action", 400, "authz.unknownAction", authz.ErrUnavailable, 1},
		{"not a service action", 400, "authz.actionNotSupported", authz.ErrUnavailable, 1},
		{"resource mismatch", 400, "authz.resourceMismatch", authz.ErrUnavailable, 1},
		{"too many checks", 400, "authz.tooManyChecks", authz.ErrUnavailable, 1},
		{"not enforced", 400, "authz.projectNotEnforced", authz.ErrUnavailable, 1},
		{"subject kind", 400, "authz.subjectNotSupported", authz.ErrUnavailable, 1},
		{"subject invalid", 401, "authz.subjectInvalid", authz.ErrSubjectInvalid, 1},
		{"identity refused", 401, "other", authz.ErrUnavailable, 1},
		{"identity forbidden", 403, "authz.subjectInvalid", authz.ErrUnavailable, 1},
		{"caller not allowed", 403, "authz.callerNotAllowed", authz.ErrUnavailable, 1},
		{"evaluation unavailable", 503, "authz.evaluationUnavailable", authz.ErrUnavailable, 2},
		{"not configured", 500, "authz.notConfigured", authz.ErrUnavailable, 1},
		{"created", 201, "", authz.ErrUnavailable, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := newConnection(t, func(w http.ResponseWriter, r *http.Request, _ []byte, _ int) {
				// The body repeats what was sent, as a careless server might.
				respond(w, tc.status, fmt.Sprintf(
					`{"error":%q,"code":%q,"exceptionId":"exception-1"}`, r.Header.Get("X-Subject-Token"), tc.code,
				))
			})
			client := newClient(t, testConfig(t, server.server.URL, &records{}))

			decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
			require.ErrorIs(t, err, tc.want)
			assert.False(t, decision.Allowed)
			assert.Len(t, server.received(), tc.calls)

			var checkErr *authz.Error
			require.ErrorAs(t, err, &checkErr)
			assert.Equal(t, tc.status, checkErr.Status)
			if tc.status >= http.StatusMultipleChoices {
				assert.Equal(t, tc.code, checkErr.Code)
				assert.Equal(t, "exception-1", checkErr.ExceptionID)
			}
			assert.NotContains(t, fmt.Sprintf("%v %+v", err, err), userCredential)
		})
	}
}

func TestDecide_TextOfConnectionIsKeptOnlyWhenHarmless(t *testing.T) {
	t.Parallel()

	for name, value := range map[string]string{
		"the credential": userCredential,
		"a header":       "Bearer x",
		"a line break":   "a\nb",
		"long":           strings.Repeat("a", 101),
	} {
		quoted, err := json.Marshal(value)
		require.NoError(t, err)
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, n int) {
			if n == 1 {
				respond(w, http.StatusForbidden, fmt.Sprintf(`{"code":%s,"exceptionId":%s}`, quoted, quoted))

				return
			}
			respond(w, http.StatusOK, fmt.Sprintf(`{"enforced":true,"results":[
				{"action":"stream:source:manage","decision":"deny","deniedBy":%s}]}`, quoted))
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		_, err = client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
		var checkErr *authz.Error
		require.ErrorAs(t, err, &checkErr, name)
		assert.Empty(t, checkErr.Code, name)
		assert.Empty(t, checkErr.ExceptionID, name)

		decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
		require.NoError(t, err, name)
		assert.Empty(t, decision.DeniedBy, name)
	}
}

func TestError_BuiltByACaller(t *testing.T) {
	t.Parallel()

	for _, err := range []*authz.Error{{}, {Status: http.StatusServiceUnavailable, Code: "x"}} {
		require.NotPanics(t, func() { _ = err.Error() })
		assert.Empty(t, err.Unwrap())
		assert.False(t, errors.Is(err, authz.ErrUnavailable))
	}
}
