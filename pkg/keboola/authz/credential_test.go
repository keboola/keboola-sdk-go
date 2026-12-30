package authz_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestDecide_ADecodingErrorKeepsNoCause(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `<html>`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)

	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	// The error of the decoder can quote the body, so there is no cause at all.
	assert.Equal(t, []error{authz.ErrUnavailable}, checkErr.Unwrap())
}

func TestDecide_AShortCredentialStaysA401(t *testing.T) {
	t.Parallel()

	for _, credential := range []string{"a", "authz", "subjectInvalid", "Bearer e"} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, http.StatusUnauthorized, `{"code":"authz.subjectInvalid"}`)
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		q := question(enforced(), ruleMustNotRun(t))
		q.Subject.Credential = authz.NewCredential(credential)
		_, err := client.Decide(context.Background(), q)
		require.ErrorIs(t, err, authz.ErrSubjectInvalid, credential)
	}
}

func TestDecide_KeepsNoPartOfALongCredential(t *testing.T) {
	t.Parallel()

	var long strings.Builder
	for i := range 60 {
		long.WriteString(strconv.Itoa(1000003 * (i + 1)))
		long.WriteByte('.')
	}
	credential := long.String()
	require.Greater(t, len(credential), 100)

	echoes := map[string]string{
		"prefix":        credential[:40],
		"middle":        credential[150:190],
		"suffix":        credential[len(credential)-12:],
		"inside a text": "invalid-" + credential[:40] + "-token",
		"short prefix":  credential[:8],
		"the longest":   credential[:100],
	}
	for name, echo := range echoes {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, n int) {
				if n == 1 {
					respond(w, http.StatusBadRequest, `{"code":"`+echo+`","exceptionId":"`+echo+`"}`)

					return
				}
				respond(w, http.StatusOK, `{"enforced":true,"results":[
					{"action":"stream:source:manage","decision":"deny","deniedBy":"`+echo+`"}]}`)
			})
			client := newClient(t, testConfig(t, server.server.URL, &records{}))
			q := question(enforced(), ruleMustNotRun(t))
			q.Subject.Credential = authz.NewCredential("Bearer " + credential)

			_, err := client.Decide(context.Background(), q)
			var checkErr *authz.Error
			require.ErrorAs(t, err, &checkErr)
			assert.Empty(t, checkErr.Code)
			assert.Empty(t, checkErr.ExceptionID)
			assert.NotContains(t, err.Error(), echo)

			decision, err := decideOne(t, client, context.Background(), q)
			require.NoError(t, err)
			assert.Empty(t, decision.DeniedBy)
		})
	}

	t.Run("a value which is none of it is kept", func(t *testing.T) {
		t.Parallel()

		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, http.StatusBadRequest, `{"code":"authz.tooManyChecks","exceptionId":"exception-0f3a9c"}`)
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))
		q := question(enforced(), ruleMustNotRun(t))
		q.Subject.Credential = authz.NewCredential(credential)

		_, err := client.Decide(context.Background(), q)
		var checkErr *authz.Error
		require.ErrorAs(t, err, &checkErr)
		assert.Equal(t, "authz.tooManyChecks", checkErr.Code)
		assert.Equal(t, "exception-0f3a9c", checkErr.ExceptionID)
	})
}

// A credential shorter than the part which is looked for is found as a whole.
func TestDecide_KeepsNoShortCredential(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusBadRequest, `{"code":"invalid-s3cr3-token","exceptionId":"exception-1"}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))
	q := question(enforced(), ruleMustNotRun(t))
	q.Subject.Credential = authz.NewCredential("s3cr3")

	_, err := client.Decide(context.Background(), q)
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Empty(t, checkErr.Code)
	assert.Equal(t, "exception-1", checkErr.ExceptionID)
}

// A value which repeats the identity of the service, which is sent with the question, is dropped as one of the
// credential of the user is.
func TestDecide_KeepsNoPartOfTheServiceIdentity(t *testing.T) {
	t.Parallel()

	echo := serviceSecret[len(serviceSecret)-12:]
	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, n int) {
		if n == 1 {
			respond(w, http.StatusBadRequest, `{"code":"`+echo+`","exceptionId":"`+echo+`"}`)

			return
		}
		respond(w, http.StatusOK, `{"enforced":true,"results":[
			{"action":"stream:source:manage","decision":"deny","deniedBy":"`+echo+`"}]}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))
	q := question(enforced(), ruleMustNotRun(t))

	_, err := client.Decide(context.Background(), q)
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Empty(t, checkErr.Code)
	assert.Empty(t, checkErr.ExceptionID)
	assert.NotContains(t, err.Error(), echo)

	decision, err := decideOne(t, client, context.Background(), q)
	require.NoError(t, err)
	assert.Empty(t, decision.DeniedBy)
}

// The transport quotes an answer which it cannot read. A cause which repeats a secret of the question is not kept.
func TestDecide_ATransportErrorQuotesNoSecret(t *testing.T) {
	t.Parallel()

	for name, secret := range map[string]string{"of the user": userCredential, "of the service": serviceSecret} {
		for shape, answer := range map[string]string{
			"a header line without a colon": "HTTP/1.1 200 OK\r\n" + secret + "\r\n\r\n",
			// The answer is complete, so without "Connection: close" the second attempt can
			// take the connection which the server is closing and never reach the server.
			"an unreadable location": "HTTP/1.1 302 Found\r\nLocation: http://[" + secret +
				"\r\nConnection: close\r\nContent-Length: 0\r\n\r\n",
			"an unreadable trailer": "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n" + secret + "\r\n\r\n",
		} {
			t.Run(name+", "+shape, func(t *testing.T) {
				t.Parallel()

				server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
					conn, buffer, err := http.NewResponseController(w).Hijack()
					if !assert.NoError(t, err) {
						return
					}
					defer func() { _ = conn.Close() }()
					_, _ = buffer.WriteString(answer)
					_ = buffer.Flush()
				})
				client := newClient(t, testConfig(t, server.server.URL, &records{}))

				_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
				require.ErrorIs(t, err, authz.ErrUnavailable)
				assert.NotContains(t, err.Error(), secret)
				assert.Len(t, server.received(), 2, "it stays a failure of the transport, which is tried twice")
			})
		}
	}
}
