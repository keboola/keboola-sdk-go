package keboola_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/keboola/keboola-sdk-go/v2/pkg/client"
	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola"
)

const (
	bearerHostEnv    = "TEST_KBC_BEARER_HOST"
	bearerProjectEnv = "TEST_KBC_BEARER_PROJECT_ID"
	bearerSessionEnv = "TEST_KBC_BEARER_SESSION_TOKEN"
	bearerPatEnv     = "TEST_KBC_BEARER_PAT"
)

// TestBearerStack reads from Storage, job-queue and scheduler of a real stack with a programmatic session token and
// with a personal access token. Each of the two is a subtest that runs when the host, the project ID and its own
// token are set, and skips otherwise.
//
// It never prints a bearer: no response is printed, and every error message goes through redact.
func TestBearerStack(t *testing.T) {
	t.Parallel()

	for name, tokenEnv := range map[string]string{"session": bearerSessionEnv, "pat": bearerPatEnv} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			values := map[string]string{}
			var missing []string
			for _, env := range []string{bearerHostEnv, bearerProjectEnv, tokenEnv} {
				values[env] = strings.TrimSpace(os.Getenv(env)) //nolint:forbidigo
				if values[env] == "" {
					missing = append(missing, env)
				}
			}
			if len(missing) > 0 {
				t.Skipf("the %s bearer is not tested, not set: %s", name, strings.Join(missing, ", "))
			}

			// A token pasted into one of these would be printed with a URL or a number error.
			for _, env := range []string{bearerHostEnv, bearerProjectEnv} {
				if strings.Contains(values[env], "kbc_") {
					t.Fatalf("%s holds a token", env)
				}
			}
			projectID, err := strconv.Atoi(values[bearerProjectEnv])
			if err != nil || projectID <= 0 {
				t.Fatalf("%s is not a positive number", bearerProjectEnv)
			}

			secret := values[tokenEnv]
			redact := func(message string) string {
				return strings.ReplaceAll(message, secret, "[redacted]")
			}
			ctx := context.Background()
			check := func(step string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %s", step, redact(err.Error()))
				}
				t.Logf("%s: ok", step)
			}

			// client.New traces nothing, unlike the test client, which can dump requests with their headers.
			c := client.New()
			bearer := "Bearer " + secret
			api, err := keboola.NewAuthorizedAPI(ctx, values[bearerHostEnv], bearer, keboola.WithClient(&c), keboola.WithProjectID(projectID))
			check("stack index", err)

			token, err := api.VerifyTokenRequest(bearer).Send(ctx)
			check("storage: verify token", err)
			if token.Owner.ID != projectID {
				t.Fatalf("storage: the token is of project %d, expected %d", token.Owner.ID, projectID)
			}

			_, err = api.ListBranchesRequest().Send(ctx)
			check("storage: list branches", err)

			_, err = api.SearchJobsRequest(keboola.WithSearchJobsLimit(1)).Send(ctx)
			check("job-queue: search jobs", err)

			_, err = api.ListSchedulesRequest().Send(ctx)
			check("scheduler: list schedules", err)
		})
	}
}
