package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateStorageToken_CanManageDevBranches(t *testing.T) {
	t.Parallel()

	enabled, disabled := true, false
	cases := []struct {
		name      string
		requested *bool
		sent      map[string]any
	}{
		{name: "unset", requested: nil, sent: map[string]any{"description": "branches"}},
		{name: "disabled", requested: &disabled, sent: map[string]any{"description": "branches", "canManageDevBranches": false}},
		{name: "enabled", requested: &enabled, sent: map[string]any{"description": "branches", "canManageDevBranches": true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/manage/projects/123/tokens", r.URL.Path)

				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, tc.sent, body)

				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id": "456", "token": "new-token", "canManageDevBranches": true}`))
			}))
			defer server.Close()

			request := NewCreateStorageTokenRequest("branches")
			request.CanManageDevBranches = tc.requested

			result, httpResponse, err := newAuthBridgeTestClient(t, server, nil).ProjectsAPI.
				CreateStorageToken(t.Context(), "123").
				CreateStorageTokenRequest(*request).
				Execute()

			require.NoError(t, err)
			defer func() { _ = httpResponse.Body.Close() }()
			require.NotNil(t, result.CanManageDevBranches)
			assert.True(t, *result.CanManageDevBranches)
		})
	}
}
