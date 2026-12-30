package authz_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

// countedError says how often its text was asked for.
type countedError struct {
	text  string
	cause error
	asked *atomic.Int32
}

func (e countedError) Error() string {
	e.asked.Add(1)

	return e.text
}

func (e countedError) Unwrap() error {
	return e.cause
}

func transportClient(t *testing.T, timeout time.Duration, transport roundTripper) *authz.Client {
	t.Helper()

	cfg := testConfig(t, "http://connection.local", &records{})
	cfg.HTTPClient = &http.Client{Transport: transport}
	cfg.Timeout = timeout

	return newClient(t, cfg)
}

func askWith(ctx context.Context, client *authz.Client, credential string) error {
	s := subject()
	s.Credential = authz.NewCredential(credential)
	_, err := client.Ask(ctx, s, []authz.Check{{Action: "queue:job:list"}})

	return err
}

// A short credential is found in an ordinary error text. The text is dropped then, what a caller tests with
// errors.Is is not.
func TestAsk_AShortCredentialKeepsTheContextError(t *testing.T) {
	t.Parallel()

	// Each is a part of `Post "http://connection.local/manage/internal/authz/check": context ...`.
	for _, credential := range []string{"a", "authz", "context", "internal/authz"} {
		blocked := func(cancel context.CancelFunc) roundTripper {
			return func(r *http.Request) (*http.Response, error) {
				cancel()
				<-r.Context().Done()

				return nil, r.Context().Err()
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		err := askWith(ctx, transportClient(t, time.Minute, blocked(cancel)), credential)
		require.ErrorIs(t, err, authz.ErrUnavailable, credential)
		require.ErrorIs(t, err, context.Canceled, credential)
		assert.NotContains(t, err.Error(), "connection.local", credential)

		err = askWith(context.Background(), transportClient(t, time.Millisecond, blocked(func() {})), credential)
		require.ErrorIs(t, err, context.DeadlineExceeded, credential)
		assert.NotContains(t, err.Error(), "connection.local", credential)
	}
}

// A transport of a service may answer with no status and no error.
func TestAsk_AnAnswerWithoutAStatusIsNoAnswer(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	client := transportClient(t, time.Minute, func(*http.Request) (*http.Response, error) {
		calls.Add(1)

		return &http.Response{Header: http.Header{}, Body: http.NoBody}, nil
	})

	err := askWith(context.Background(), client, userCredential)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Zero(t, checkErr.Status)
	assert.EqualValues(t, 2, calls.Load())
}

// A transport error is kept while its whole text, with what the client puts in front of it, has up to 4 KiB.
func TestAsk_ATransportErrorTextIsKeptUpTo4KiB(t *testing.T) {
	t.Parallel()

	const prefix = `Post "http://connection.local/manage/internal/authz/check": `
	for name, size := range map[string]struct {
		length int
		kept   bool
	}{
		"at the limit":    {length: 4 << 10, kept: true},
		"above the limit": {length: 4<<10 + 1, kept: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var asked atomic.Int32
			text := strings.Repeat("x", size.length-len(prefix))
			client := transportClient(t, time.Minute, func(*http.Request) (*http.Response, error) {
				return nil, countedError{text: text, cause: context.DeadlineExceeded, asked: &asked}
			})

			err := askWith(context.Background(), client, userCredential)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			var counted countedError
			assert.Equal(t, size.kept, errors.As(err, &counted))
			assert.Equal(t, size.kept, strings.Contains(err.Error(), prefix+text))
		})
	}
}

// The text of a transport error can quote a header of megabytes. Such a text is not kept.
func TestAsk_ALongTransportErrorIsNotKept(t *testing.T) {
	t.Parallel()

	var asked atomic.Int32
	long := strings.Repeat("x", 1<<20)
	client := transportClient(t, time.Minute, func(*http.Request) (*http.Response, error) {
		return nil, countedError{text: long, cause: context.DeadlineExceeded, asked: &asked}
	})

	err := askWith(context.Background(), client, userCredential)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	// One text for each of the two attempts, whatever the number of secrets.
	assert.EqualValues(t, 2, asked.Load())
	assert.Less(t, len(err.Error()), 200)
	var counted countedError
	assert.False(t, errors.As(err, &counted))
}

// An *authz.Error which a transport returns is a failure of the transport like any other one.
func TestAsk_AnErrorOfThePackageFromTheTransportIsNoAnswer(t *testing.T) {
	t.Parallel()

	client := transportClient(t, time.Minute, func(*http.Request) (*http.Response, error) {
		return nil, &authz.Error{Code: userCredential}
	})

	err := askWith(context.Background(), client, userCredential)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.NotContains(t, err.Error(), userCredential)
}
