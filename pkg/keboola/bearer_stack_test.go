package keboola_test

import (
	"context"
	"os"
	"sort"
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
// with a personal access token. It skips when none of its four variables is set and fails when only some are.
//
// It never prints a bearer: no response is printed, and every error message goes through redact.
func TestBearerStack(t *testing.T) {
	t.Parallel()

	values := map[string]string{}
	var missing []string
	for _, name := range []string{bearerHostEnv, bearerProjectEnv, bearerSessionEnv, bearerPatEnv} {
		values[name] = strings.TrimSpace(os.Getenv(name)) //nolint:forbidigo
		if values[name] == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == len(values) {
		t.Skip("no bearer is given, set " + bearerHostEnv + ", " + bearerProjectEnv + ", " + bearerSessionEnv + " and " + bearerPatEnv)
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("only some of the variables are set, missing: %s", strings.Join(missing, ", "))
	}

	// A token pasted into one of these would be printed with a URL or a number error.
	for _, name := range []string{bearerHostEnv, bearerProjectEnv} {
		if strings.Contains(values[name], "kbc_") {
			t.Fatalf("%s holds a token", name)
		}
	}
	projectID, err := strconv.Atoi(values[bearerProjectEnv])
	if err != nil || projectID <= 0 {
		t.Fatalf("%s is not a positive number", bearerProjectEnv)
	}

	secrets := []string{values[bearerSessionEnv], values[bearerPatEnv]}
	redact := func(message string) string {
		for _, secret := range secrets {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
		return message
	}

	for name, secret := range map[string]string{"session": values[bearerSessionEnv], "pat": values[bearerPatEnv]} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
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
