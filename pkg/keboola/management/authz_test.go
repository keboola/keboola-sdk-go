package management_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

func TestAuthzCheck_RequiresTheCredentialAndTheBody(t *testing.T) {
	t.Parallel()

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ }))
	t.Cleanup(server.Close)

	cfg := management.NewConfiguration()
	cfg.Servers = management.ServerConfigurations{{URL: server.URL}}
	api := management.NewAPIClient(cfg).AuthzAPI()
	body := management.AuthzCheckRequest{ProjectID: 1}

	for _, credential := range []string{"", "  ", "Bearer", "bearer\t "} {
		_, _, err := api.Check(context.Background()).SubjectToken(credential).AuthzCheckRequest(body).Execute()
		require.ErrorContains(t, err, "subjectToken is required", "%q", credential)
	}

	_, _, err := api.Check(context.Background()).SubjectToken("c").Execute()
	require.ErrorContains(t, err, "authzCheckRequest is required")

	assert.Zero(t, calls)
}

func TestBearerValue(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]string{
		"abc": "abc", " Bearer abc ": "abc", "bearer\tabc": "abc", "BEARER  abc": "abc",
		"Bearer": "", "Bearer \t": "", "Bearerabc": "Bearerabc", "": "",
	} {
		assert.Equal(t, want, management.BearerValue(value), "%q", value)
	}
}

// A branch which was named is sent as it is, so that the question never turns into one about the project.
func TestAuthzCheck_ANamedBranchIsNeverDropped(t *testing.T) {
	t.Parallel()

	for _, id := range []int{0, -1, 5} {
		encoded, err := json.Marshal(management.AuthzCheck{Action: "a", BranchID: management.AuthzBranchID(id)})
		require.NoError(t, err)
		assert.JSONEq(t, fmt.Sprintf(`{"action":"a","branchId":%d}`, id), string(encoded))
	}

	encoded, err := json.Marshal(management.AuthzCheck{Action: "a"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"action":"a"}`, string(encoded))
}

func TestAuthzBranch_ShowsWhatItNames(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		branch     management.AuthzBranch
		text, json string
	}{
		"no branch": {management.AuthzBranch{}, "none", "null"},
		"default":   {management.AuthzDefaultBranch(), "default", `"default"`},
		"an id":     {management.AuthzBranchID(5), "5", "5"},
		"id zero":   {management.AuthzBranchID(0), "0", "0"},
	}
	for name, tc := range cases {
		assert.Equal(t, tc.text, fmt.Sprint(tc.branch), name)

		// Without omitzero, as a record of a service would hold it.
		encoded, err := json.Marshal(struct{ Branch management.AuthzBranch }{tc.branch})
		require.NoError(t, err, name)
		assert.JSONEq(t, `{"Branch":`+tc.json+`}`, string(encoded), name)
	}
}
