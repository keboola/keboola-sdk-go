package authz_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestStageOf(t *testing.T) {
	t.Parallel()

	cases := []struct {
		features []string
		stage    authz.Stage
	}{
		{nil, authz.StageLegacy},
		{[]string{"something", "authz-unknown"}, authz.StageLegacy},
		{[]string{"authz-shadow"}, authz.StageShadow},
		{[]string{"authz-compatible"}, authz.StageEnforced},
		{[]string{"authz-fine-grained"}, authz.StageEnforced},
		{[]string{"authz-legacy-retired"}, authz.StageEnforced},
		{[]string{"authz-shadow", "authz-compatible"}, authz.StageEnforced},
		{[]string{"authz-fine-grained", "authz-shadow"}, authz.StageEnforced},
	}

	for _, tc := range cases {
		assert.Equal(t, tc.stage, authz.StageOf(tc.features), "%v", tc.features)
	}
}
