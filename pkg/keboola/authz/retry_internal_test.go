package authz

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The identity of the service which cannot be read is a failure of this process,
// which a second call would meet again.
func TestCall_AFailureOfTheIdentityIsNotRetried(t *testing.T) {
	t.Parallel()

	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))

	for name, path := range map[string]string{
		"a directory": t.TempDir(), "missing": filepath.Join(t.TempDir(), "none"), "empty": empty,
	} {
		client, err := NewClient(Config{
			ConnectionURL:           "http://127.0.0.1:1",
			ServiceAccountTokenPath: path,
			HTTPClient:              &http.Client{},
			Timeout:                 10 * time.Second,
			ShadowTimeout:           time.Second,
			ShadowConcurrency:       1,
			Recorder:                RecorderFunc(func(context.Context, Comparison) {}),
		})
		require.NoError(t, err)

		request, err := newRequest(
			Subject{ProjectID: 1, Credential: NewCredential("c"), ClientIP: "203.0.113.7"},
			[]Check{{Action: ActionJobList}},
		)
		require.NoError(t, err)
		_, err = client.call(context.Background(), NewCredential("c"), request, client.timeout)

		require.ErrorIs(t, err, ErrUnavailable, name)
		assert.False(t, isRetryable(context.Background(), err), name)
	}
}
