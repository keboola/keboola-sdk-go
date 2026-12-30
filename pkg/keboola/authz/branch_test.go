package authz_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

// A branch which was named is sent as it is, so that the question never turns
// into one about the project.
func TestCheck_ANamedBranchIsNeverDropped(t *testing.T) {
	t.Parallel()

	for _, id := range []int{0, -1, 5} {
		encoded, err := json.Marshal(authz.Check{Action: "a", BranchID: authz.BranchID(id)})
		require.NoError(t, err)
		assert.JSONEq(t, fmt.Sprintf(`{"action":"a","branchId":%d}`, id), string(encoded))
	}

	encoded, err := json.Marshal(authz.Check{Action: "a"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"action":"a"}`, string(encoded))
}

func TestBranch_ShowsWhatItNames(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		branch     authz.Branch
		text, json string
	}{
		"no branch": {authz.Branch{}, "none", "null"},
		"default":   {authz.DefaultBranch(), "default", `"default"`},
		"an id":     {authz.BranchID(5), "5", "5"},
		"id zero":   {authz.BranchID(0), "0", "0"},
	}
	for name, tc := range cases {
		assert.Equal(t, tc.text, fmt.Sprint(tc.branch), name)

		// Without omitzero, as a record of a service would hold it.
		encoded, err := json.Marshal(struct{ Branch authz.Branch }{tc.branch})
		require.NoError(t, err, name)
		assert.JSONEq(t, `{"Branch":`+tc.json+`}`, string(encoded), name)
	}
}
