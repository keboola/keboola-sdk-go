package authz_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

const (
	userCredential = "sentinel-user-credential"
	serviceSecret  = "sentinel-service-identity"
)

type receivedCall struct {
	Method, Path, Subject, Identity string
	Body                            string
}

type connection struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []receivedCall
}

// newConnection serves the check. The handler gets the number of the call, from 1.
func newConnection(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte, n int)) *connection {
	t.Helper()

	c := &connection{}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls = append(c.calls, receivedCall{
			Method:   r.Method,
			Path:     r.URL.Path,
			Subject:  r.Header.Get("X-Subject-Token"),
			Identity: r.Header.Get("X-Kubernetes-Authorization"),
			Body:     string(body),
		})
		n := len(c.calls)
		c.mu.Unlock()
		handler(w, r, body, n)
	}))
	t.Cleanup(c.server.Close)

	return c
}

func (c *connection) received() []receivedCall {
	c.mu.Lock()
	defer c.mu.Unlock()

	return append([]receivedCall(nil), c.calls...)
}

func respond(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func flush(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// answerAll answers every check of the request with one decision.
func answerAll(enforced bool, decision string) func(http.ResponseWriter, *http.Request, []byte, int) {
	return func(w http.ResponseWriter, _ *http.Request, body []byte, _ int) {
		var request struct {
			Checks []struct {
				Action string `json:"action"`
			} `json:"checks"`
		}
		_ = json.Unmarshal(body, &request)

		results := make([]map[string]string, len(request.Checks))
		for i, check := range request.Checks {
			results[i] = map[string]string{"action": check.Action, "decision": decision}
			if decision == "deny" {
				results[i]["deniedBy"] = "userRole"
			}
		}

		out, _ := json.Marshal(map[string]any{"catalogRevision": 1, "enforced": enforced, "results": results})
		respond(w, http.StatusOK, string(out))
	}
}

type records struct {
	mu    sync.Mutex
	items []authz.Comparison
}

func (r *records) RecordAuthzComparison(_ context.Context, comparison authz.Comparison) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.items = append(r.items, comparison)
}

func (r *records) all() []authz.Comparison {
	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]authz.Comparison(nil), r.items...)
}

func testConfig(t *testing.T, url string, recorder authz.Recorder) authz.Config {
	t.Helper()

	path := filepath.Join(t.TempDir(), "identity")
	require.NoError(t, os.WriteFile(path, []byte(serviceSecret+"\n"), 0o600))

	return authz.Config{
		ConnectionURL:           url,
		ServiceAccountTokenPath: path,
		Timeout:                 2 * time.Second,
		ShadowTimeout:           2 * time.Second,
		ShadowConcurrency:       4,
		Recorder:                recorder,
	}
}

func newClient(t *testing.T, cfg authz.Config) *authz.Client {
	t.Helper()

	client, err := authz.NewClient(cfg)
	require.NoError(t, err)

	return client
}

func closeClient(t *testing.T, client *authz.Client) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, client.Close(ctx))
}

func subject() authz.Subject {
	return authz.Subject{ProjectID: 123, Credential: authz.NewCredential(userCredential), ClientIP: "203.0.113.7"}
}

func question(features []string, rule func(authz.Check) bool) authz.Question {
	return authz.Question{
		ProjectFeatures: features,
		Subject:         subject(),
		Checks:          []authz.Check{{Action: authz.ActionStreamSourceManage}},
		Rule:            rule,
	}
}

func ruleSays(allowed bool) func(authz.Check) bool {
	return func(authz.Check) bool { return allowed }
}

func ruleMustNotRun(t *testing.T) func(authz.Check) bool {
	t.Helper()

	return func(authz.Check) bool {
		t.Error("the rule must not decide in an enforced project")

		return true
	}
}

// decideOne decides a Question with one check.
func decideOne(t *testing.T, client *authz.Client, ctx context.Context, q authz.Question) (authz.Decision, error) {
	t.Helper()

	decisions, err := client.Decide(ctx, q)
	if len(decisions) != 1 {
		require.Error(t, err)

		return authz.Decision{}, err
	}

	return decisions[0], err
}

func enforced() []string { return []string{authz.FeatureCompatible} }

// mixedList is a list of 210 checks of which the rule refuses every third one.
func mixedList(features []string) authz.Question {
	q := question(features, func(check authz.Check) bool { return check.ComponentID != "refused" })
	q.Checks = make([]authz.Check, 210)
	for i := range q.Checks {
		q.Checks[i] = authz.Check{Action: authz.ActionJobRun, BranchID: authz.BranchID(i + 1), ComponentID: "allowed"}
		if i%3 == 0 {
			q.Checks[i].ComponentID = "refused"
		}
	}

	return q
}

func assertRuleDecisions(t *testing.T, decisions []authz.Decision) {
	t.Helper()

	require.Len(t, decisions, 210)
	for i, decision := range decisions {
		assert.Equal(t, authz.Decision{Allowed: i%3 != 0, Source: authz.SourceRule}, decision, i)
	}
}

// byBranch indexes records by the place of their check in mixedList.
func byBranch(t *testing.T, comparisons []authz.Comparison) map[int]authz.Comparison {
	t.Helper()

	out := map[int]authz.Comparison{}
	for _, comparison := range comparisons {
		encoded, err := comparison.Branch.MarshalJSON()
		require.NoError(t, err)
		id, err := strconv.Atoi(string(encoded))
		require.NoError(t, err)
		out[id-1] = comparison
	}
	require.Len(t, out, len(comparisons), "one record per check")

	return out
}

// answerByBranch allows every check but the ones at the given places of mixedList.
func answerByBranch(enforcedParts map[int]bool, refused map[int]bool) func(http.ResponseWriter, *http.Request, []byte, int) {
	return func(w http.ResponseWriter, _ *http.Request, body []byte, n int) {
		var request struct {
			Checks []struct {
				Action   string `json:"action"`
				BranchID int    `json:"branchId"`
			} `json:"checks"`
		}
		_ = json.Unmarshal(body, &request)

		results := make([]map[string]string, len(request.Checks))
		for i, check := range request.Checks {
			decision := "allow"
			if refused[check.BranchID-1] {
				decision = "deny"
			}
			results[i] = map[string]string{"action": check.Action, "decision": decision}
		}
		out, _ := json.Marshal(map[string]any{"enforced": enforcedParts[n], "results": results})
		respond(w, http.StatusOK, string(out))
	}
}

type panickingTransport struct{}

func (panickingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	panic(req.Header.Get("X-Subject-Token"))
}

type syncBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.text.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.text.String()
}

// slogText returns what both handlers of log/slog print for the value.
func slogText(value any) string {
	var out strings.Builder
	slog.New(slog.NewTextHandler(&out, nil)).Info("m", "v", value)
	slog.New(slog.NewJSONHandler(&out, nil)).Info("m", "v", value)

	return out.String()
}
