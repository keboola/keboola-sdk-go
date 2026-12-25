package authz_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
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

func TestDecide_LegacyAsksNothing(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))

	for _, allowed := range []bool{true, false} {
		decision, err := decideOne(t, client, context.Background(), question(nil, ruleSays(allowed)))
		require.NoError(t, err)
		assert.Equal(t, authz.Decision{Allowed: allowed, Source: authz.SourceRule}, decision)
	}

	closeClient(t, client)
	assert.Empty(t, server.received())
	assert.Empty(t, recorder.all())
}

func TestDecide_EnforcedRequestAndAnswer(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL+"/", &records{}))

	decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.NoError(t, err)
	assert.Equal(t, authz.Decision{Allowed: true, Source: authz.SourceConnection}, decision)

	calls := server.received()
	require.Len(t, calls, 1)
	assert.Equal(t, http.MethodPost, calls[0].Method)
	assert.Equal(t, "/manage/internal/authz/check", calls[0].Path)
	assert.Equal(t, "Bearer "+userCredential, calls[0].Subject)
	assert.Equal(t, "Bearer "+serviceSecret, calls[0].Identity)
	assert.JSONEq(t,
		`{"projectId":123,"clientIp":"203.0.113.7","checks":[{"action":"stream:source:manage"}]}`, calls[0].Body,
	)
}

func TestAsk_EncodesBranchAndComponent(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{
		{Action: authz.ActionVaultVariableUpdate, BranchID: authz.BranchID(456)},
		{Action: authz.ActionJobRun, BranchID: authz.DefaultBranch(), ComponentID: "keboola.ex-db-mysql"},
	})
	require.NoError(t, err)

	calls := server.received()
	require.Len(t, calls, 1)
	assert.JSONEq(t, `{"projectId":123,"clientIp":"203.0.113.7","checks":[
		{"action":"vault:variable:update","branchId":456},
		{"action":"queue:job:run","branchId":"default","componentId":"keboola.ex-db-mysql"}
	]}`, calls[0].Body)
}

func TestAsk_SendsNoAddressForAReceivedAssertion(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for _, address := range []string{"", "10.0.0.1", "not an address"} {
		sent := subject()
		sent.ClientIP, sent.ReceivedAssertion = address, true
		_, err := client.Ask(context.Background(), sent, []authz.Check{{Action: authz.ActionJobList}})
		require.NoError(t, err, address)
	}

	calls := server.received()
	require.Len(t, calls, 3)
	for _, call := range calls {
		assert.JSONEq(t, `{"projectId":123,"checks":[{"action":"queue:job:list"}]}`, call.Body)
	}
}

func TestDisabled_TheRuleDecidesAndIsRecorded(t *testing.T) {
	t.Parallel()

	_, err := authz.Disabled(nil)
	require.Error(t, err)

	recorder := &records{}
	client, err := authz.Disabled(recorder)
	require.NoError(t, err)
	for _, features := range [][]string{nil, {authz.FeatureShadow}, enforced()} {
		decision, err := decideOne(t, client, context.Background(), question(features, ruleSays(true)))
		require.NoError(t, err)
		assert.Equal(t, authz.Decision{Allowed: true, Source: authz.SourceRule}, decision)
	}

	list := question(enforced(), ruleSays(false))
	list.Checks = []authz.Check{{Action: authz.ActionJobList}, {Action: authz.ActionScheduleList}}
	decisions, err := client.Decide(context.Background(), list)
	require.NoError(t, err)
	assert.Equal(t, []authz.Decision{{Source: authz.SourceRule}, {Source: authz.SourceRule}}, decisions)

	_, err = client.Ask(context.Background(), subject(), []authz.Check{{Action: authz.ActionJobList}})
	require.ErrorIs(t, err, authz.ErrUnavailable)
	closeClient(t, client)

	var actions []string
	for _, comparison := range recorder.all() {
		assert.Equal(t, authz.OutcomeSwitchedOff, comparison.Outcome)
		actions = append(actions, comparison.Action)
	}
	assert.Equal(t, []string{
		authz.ActionStreamSourceManage, authz.ActionStreamSourceManage, authz.ActionJobList, authz.ActionScheduleList,
	}, actions, "a Legacy project is not recorded")
}

func TestDisabled_RecordsNothingAfterClose(t *testing.T) {
	t.Parallel()

	recorder := &records{}
	client, err := authz.Disabled(recorder)
	require.NoError(t, err)
	closeClient(t, client)

	decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleSays(true)))
	require.NoError(t, err)
	assert.Equal(t, authz.Decision{Allowed: true, Source: authz.SourceRule}, decision)
	assert.Empty(t, recorder.all())
}

func TestDisabled_CloseWaitsForARecordBeingWritten(t *testing.T) {
	t.Parallel()

	writing, release := make(chan struct{}), make(chan struct{})
	var written atomic.Bool
	client, err := authz.Disabled(authz.RecorderFunc(func(context.Context, authz.Comparison) {
		close(writing)
		<-release
		written.Store(true)
	}))
	require.NoError(t, err)

	decided := make(chan error, 1)
	go func() {
		_, err := client.Decide(context.Background(), question(enforced(), ruleSays(true)))
		decided <- err
	}()
	<-writing

	// The context is alive when Close is called, so only a Close which waits
	// for the record can see it end.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Close(ctx), context.DeadlineExceeded)

	close(release)
	closeClient(t, client)
	assert.True(t, written.Load())
	require.NoError(t, <-decided)
}

func TestDecide_EnforcedDeny(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `{"catalogRevision":1,"enforced":true,"added":1,"results":[
			{"action":"stream:source:manage","decision":"deny","deniedBy":"aReasonOfTheFuture"}]}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.NoError(t, err)
	assert.Equal(t, authz.Decision{DeniedBy: "aReasonOfTheFuture", Source: authz.SourceConnection}, decision)
}

func TestDecide_AnswerWhichIsNoAnswer(t *testing.T) {
	t.Parallel()

	result := `{"action":"stream:source:manage","decision":"allow"}`
	cases := map[string]string{
		"empty":            ``,
		"null":             `null`,
		"not JSON":         `<html>` + userCredential,
		"no enforced":      `{"results":[` + result + `]}`,
		"not enforced":     `{"enforced":false,"results":[` + result + `]}`,
		"no results":       `{"enforced":true,"results":[]}`,
		"more results":     `{"enforced":true,"results":[` + result + `,` + result + `]}`,
		"another action":   `{"enforced":true,"results":[{"action":"queue:job:list","decision":"allow"}]}`,
		"unknown decision": `{"enforced":true,"results":[{"action":"stream:source:manage","decision":"maybe"}]}`,
	}

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
				respond(w, http.StatusOK, body)
			})
			client := newClient(t, testConfig(t, server.server.URL, &records{}))

			decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
			require.ErrorIs(t, err, authz.ErrUnavailable)
			assert.False(t, decision.Allowed)
			assert.NotContains(t, err.Error(), userCredential)
		})
	}
}

func TestDecide_WhatCannotBeAskedIsUnavailable(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	changes := map[string]func(*authz.Subject){
		"no project":      func(s *authz.Subject) { s.ProjectID = 0 },
		"no credential":   func(s *authz.Subject) { s.Credential = authz.NewCredential(" ") },
		"zero credential": func(s *authz.Subject) { s.Credential = authz.Credential{} },
		"no address":      func(s *authz.Subject) { s.ClientIP = "" },
		"bad address":     func(s *authz.Subject) { s.ClientIP = "10.0.0.1, 10.0.0.2" },
		"zoned address":   func(s *authz.Subject) { s.ClientIP = "::1%foo, 10.0.0.2" },
	}
	for name, change := range changes {
		q := question(enforced(), ruleMustNotRun(t))
		change(&q.Subject)
		_, err := client.Decide(context.Background(), q)
		require.ErrorIs(t, err, authz.ErrUnavailable, name)
	}

	_, err := client.Ask(context.Background(), subject(), nil)
	require.ErrorIs(t, err, authz.ErrUnavailable)

	_, err = client.Decide(context.Background(), question(enforced(), nil))
	require.Error(t, err)

	assert.Empty(t, server.received())
}

func TestDecide_RetriesOnce(t *testing.T) {
	t.Parallel()

	failures := map[string]func(w http.ResponseWriter, r *http.Request){
		"502":     func(w http.ResponseWriter, _ *http.Request) { respond(w, http.StatusBadGateway, `{}`) },
		"503":     func(w http.ResponseWriter, _ *http.Request) { respond(w, http.StatusServiceUnavailable, `{}`) },
		"504":     func(w http.ResponseWriter, _ *http.Request) { respond(w, http.StatusGatewayTimeout, `{}`) },
		"timeout": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		"broken connection": func(w http.ResponseWriter, _ *http.Request) {
			panic(http.ErrAbortHandler)
		},
		"body stalls": func(w http.ResponseWriter, r *http.Request) {
			respond(w, http.StatusOK, `{"enforced":true`)
			flush(w)
			<-r.Context().Done()
		},
		"body cut off": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			respond(w, http.StatusOK, `{"enforced":true`)
			flush(w)
			panic(http.ErrAbortHandler)
		},
	}

	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ok := answerAll(true, "allow")
			server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
				if n == 1 {
					fail(w, r)

					return
				}
				ok(w, r, body, n)
			})
			cfg := testConfig(t, server.server.URL, &records{})
			cfg.Timeout = 300 * time.Millisecond
			client := newClient(t, cfg)

			decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
			require.NoError(t, err)
			assert.True(t, decision.Allowed)
			assert.Len(t, server.received(), 2)
		})
	}
}

func TestDecide_NoRetryForACallerWhoLeft(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	server := newConnection(t, func(_ http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		cancel()
		<-r.Context().Done()
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Decide(ctx, question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, server.received(), 1)
}

func TestDecide_FollowsNoRedirect(t *testing.T) {
	t.Parallel()

	target := newConnection(t, answerAll(true, "allow"))
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		http.Redirect(w, r, target.server.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{}
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Empty(t, target.received())
	assert.Nil(t, cfg.HTTPClient.CheckRedirect, "the client of the caller stays untouched")
	assert.Nil(t, cfg.HTTPClient.Transport, "the client of the caller stays untouched")
}

// A second burst of calls runs on the connections of the first one. The default
// transport would keep two of them.
func TestNewClient_KeepsIdleConnectionsOfTheDefaultTransport(t *testing.T) {
	t.Parallel()

	const atOnce = 8

	for name, httpClient := range map[string]*http.Client{"no client": nil, "no transport": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Every call of a burst waits for the others, so each needs a
			// connection of its own.
			var lock sync.Mutex
			waiting, all := 0, make(chan struct{})
			arrive := func() <-chan struct{} {
				lock.Lock()
				defer lock.Unlock()

				burst := all
				if waiting++; waiting == atOnce {
					waiting, all = 0, make(chan struct{})
					close(burst)
				}

				return burst
			}

			var opened atomic.Int32
			ok := answerAll(true, "allow")
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				<-arrive()
				ok(w, r, body, 0)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					opened.Add(1)
				}
			}
			server.Start()
			t.Cleanup(server.Close)

			cfg := testConfig(t, server.URL, &records{})
			cfg.HTTPClient = httpClient
			client := newClient(t, cfg)

			for range 2 {
				var burst sync.WaitGroup
				for range atOnce {
					burst.Go(func() {
						_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: authz.ActionJobList}})
						assert.NoError(t, err)
					})
				}
				burst.Wait()
			}

			assert.Equal(t, int32(atOnce), opened.Load())
		})
	}
}

func TestDecide_UnreadableServiceIdentity(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.ServiceAccountTokenPath = t.TempDir()
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Empty(t, server.received())
}

func TestAsk_SplitsLongLists(t *testing.T) {
	t.Parallel()

	for count, calls := range map[int]int{100: 1, 101: 2, 201: 3} {
		server := newConnection(t, answerAll(true, "allow"))
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		checks := make([]authz.Check, count)
		for i := range checks {
			checks[i] = authz.Check{Action: authz.ActionVaultVariableList, BranchID: authz.BranchID(i + 1)}
		}

		results, err := client.Ask(context.Background(), subject(), checks)
		require.NoError(t, err)
		assert.Len(t, results, count)
		assert.Len(t, server.received(), calls)
	}
}

func TestAsk_OneFailedPartFailsTheWhole(t *testing.T) {
	t.Parallel()

	ok := answerAll(true, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		if n > 1 {
			respond(w, http.StatusInternalServerError, `{}`)

			return
		}
		ok(w, r, body, n)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	checks := make([]authz.Check, 101)
	for i := range checks {
		checks[i] = authz.Check{Action: authz.ActionJobList}
	}

	results, err := client.Ask(context.Background(), subject(), checks)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Nil(t, results)
}

func TestNewClient_RequiresConfig(t *testing.T) {
	t.Parallel()

	changes := map[string]func(*authz.Config){
		"url":            func(c *authz.Config) { c.ConnectionURL = "" },
		"url scheme":     func(c *authz.Config) { c.ConnectionURL = "connection.example.com" },
		"timeout":        func(c *authz.Config) { c.Timeout = 0 },
		"shadow timeout": func(c *authz.Config) { c.ShadowTimeout = 0 },
		"concurrency":    func(c *authz.Config) { c.ShadowConcurrency = 0 },
		"recorder":       func(c *authz.Config) { c.Recorder = nil },
	}
	for name, change := range changes {
		cfg := testConfig(t, "https://connection.example.com", &records{})
		change(&cfg)
		client, err := authz.NewClient(cfg)
		require.Error(t, err, name)
		assert.Nil(t, client, name)
		assert.False(t, errors.Is(err, authz.ErrUnavailable), name)
	}
}

func TestDecide_TakesAList(t *testing.T) {
	t.Parallel()

	// 210 checks of which the ones at these places are refused, so that a part
	// out of order or an answer at the wrong item shows.
	refused := map[int]bool{7: true, 8: true, 100: true, 101: true, 205: true}
	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, body []byte, _ int) {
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
		out, _ := json.Marshal(map[string]any{"enforced": true, "results": results})
		respond(w, http.StatusOK, string(out))
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	q := question(enforced(), ruleMustNotRun(t))
	q.Checks = make([]authz.Check, 210)
	for i := range q.Checks {
		q.Checks[i] = authz.Check{Action: authz.ActionVaultVariableList, BranchID: authz.BranchID(i + 1)}
	}

	decisions, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	require.Len(t, decisions, len(q.Checks))
	for i, decision := range decisions {
		assert.Equal(t, !refused[i], decision.Allowed, i)
	}
	assert.Len(t, server.received(), 3)
}

func TestDecide_AnErrorRefusesEveryCheck(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusInternalServerError, `{}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	q := question(enforced(), ruleMustNotRun(t))
	q.Checks = []authz.Check{{Action: authz.ActionJobList}, {Action: authz.ActionScheduleList}}
	decisions, err := client.Decide(context.Background(), q)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Equal(t, []authz.Decision{{Source: authz.SourceConnection}, {Source: authz.SourceConnection}}, decisions)

	q.Checks = nil
	decisions, err = client.Decide(context.Background(), q)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Empty(t, decisions)
}

func TestDecide_OnlyStatus200IsAnAnswer(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusCreated, http.StatusAccepted} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, status, `{"enforced":true,"results":[{"action":"stream:source:manage","decision":"allow"}]}`)
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
		require.ErrorIs(t, err, authz.ErrUnavailable)
		assert.False(t, decision.Allowed)
	}
}

func TestDecide_ATooLargeAnswerIsNoAnswer(t *testing.T) {
	t.Parallel()

	body := `{"enforced":true,"results":[{"action":"stream:source:manage","decision":"allow"}]}`
	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, body+strings.Repeat(" ", 1<<20))
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.False(t, decision.Allowed)
	assert.Len(t, server.received(), 1)
}

func TestDecide_ADecodingErrorKeepsNoCause(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `<html>`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)

	var apiErr *management.GenericOpenAPIError
	assert.False(t, errors.As(err, &apiErr), "the error of the decoder carries the body")
}

func TestNewClient_KeepsNoCookies(t *testing.T) {
	t.Parallel()

	var cookies atomic.Int32
	ok := answerAll(true, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		cookies.Add(int32(len(r.Cookies())))
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "of-one-user"})
		ok(w, r, body, n)
	})
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Jar: jar}
	client := newClient(t, cfg)

	for range 2 {
		_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
		require.NoError(t, err)
	}
	assert.Zero(t, cookies.Load())
	assert.NotNil(t, cfg.HTTPClient.Jar, "the client of the caller stays untouched")
}

func TestAsk_SendsStoredBranch(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{
		{Action: authz.ActionVaultVariableList, BranchID: authz.BranchID(5), StoredBranch: true},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"projectId":123,"clientIp":"203.0.113.7","checks":[
		{"action":"vault:variable:list","branchId":5,"storedBranch":true}]}`, server.received()[0].Body)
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

func TestDecide_AMixedListByTheRule(t *testing.T) {
	t.Parallel()

	recorder := &records{}
	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, recorder))
	decisions, err := client.Decide(context.Background(), mixedList(nil))
	require.NoError(t, err)
	assertRuleDecisions(t, decisions)
	assert.Empty(t, recorder.all())

	disabled, err := authz.Disabled(recorder)
	require.NoError(t, err)
	decisions, err = disabled.Decide(context.Background(), mixedList(enforced()))
	require.NoError(t, err)
	assertRuleDecisions(t, decisions)

	recorded := byBranch(t, recorder.all())
	require.Len(t, recorded, 210)
	for i, comparison := range recorded {
		assert.Equal(t, authz.OutcomeSwitchedOff, comparison.Outcome, i)
		assert.Equal(t, i%3 != 0, comparison.RuleAllowed, i)
	}
	assert.Empty(t, server.received())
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

func TestNewClient_TheTimeoutOfAGivenClientDoesNotApply(t *testing.T) {
	t.Parallel()

	ok := answerAll(true, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		time.Sleep(100 * time.Millisecond)
		ok(w, r, body, n)
	})
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Timeout: 10 * time.Millisecond}
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Millisecond, cfg.HTTPClient.Timeout, "the client of the caller stays untouched")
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

func TestAsk_ABranchIDWhichIsNoneIsRefused(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for _, id := range []int{0, -1} {
		for _, stored := range []bool{false, true} {
			_, err := client.Ask(context.Background(), subject(), []authz.Check{
				{Action: authz.ActionVaultVariableList, BranchID: authz.BranchID(id), StoredBranch: stored},
			})
			require.ErrorIs(t, err, authz.ErrUnavailable, id)
		}
	}
	assert.Empty(t, server.received())
}
