package authz_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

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
		{Action: "vault:variable:update", BranchID: authz.BranchID(456)},
		{Action: "queue:job:run", BranchID: authz.DefaultBranch(), ComponentID: "keboola.ex-db-mysql"},
	})
	require.NoError(t, err)

	calls := server.received()
	require.Len(t, calls, 1)
	assert.JSONEq(t, `{"projectId":123,"clientIp":"203.0.113.7","checks":[
		{"action":"vault:variable:update","branchId":456},
		{"action":"queue:job:run","branchId":"default","componentId":"keboola.ex-db-mysql"}
	]}`, calls[0].Body)
}

func TestAsk_SendsTheAddressOfTheUser(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	addresses := []string{"203.0.113.7", "2001:db8::1", "::1", "::ffff:203.0.113.7"}
	for _, address := range addresses {
		sent := subject()
		sent.ClientIP = address
		_, err := client.Ask(context.Background(), sent, []authz.Check{{Action: "queue:job:list"}})
		require.NoError(t, err, address)
	}

	calls := server.received()
	require.Len(t, calls, len(addresses))
	for i, address := range addresses {
		assert.JSONEq(t,
			`{"projectId":123,"clientIp":"`+address+`","checks":[{"action":"queue:job:list"}]}`, calls[i].Body,
		)
	}
}

func TestAsk_SendsNoAddressForAReceivedAssertion(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for _, address := range []string{"", "10.0.0.1", "not an address"} {
		sent := subject()
		sent.ClientIP, sent.ReceivedAssertion = address, true
		_, err := client.Ask(context.Background(), sent, []authz.Check{{Action: "queue:job:list"}})
		require.NoError(t, err, address)
	}

	calls := server.received()
	require.Len(t, calls, 3)
	for _, call := range calls {
		assert.JSONEq(t, `{"projectId":123,"checks":[{"action":"queue:job:list"}]}`, call.Body)
	}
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
			var checkErr *authz.Error
			require.ErrorAs(t, err, &checkErr)
			// An answer which is read but not enforced leaves no status in the error.
			if name != "not enforced" {
				assert.Equal(t, http.StatusOK, checkErr.Status)
			}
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

	negative := subject()
	negative.ProjectID = -1
	_, err = client.Ask(context.Background(), negative, []authz.Check{{Action: "queue:job:list"}})
	require.ErrorIs(t, err, authz.ErrUnavailable)

	// Every check is looked at, not only the first.
	_, err = client.Ask(context.Background(), subject(), []authz.Check{
		{Action: "queue:job:list"}, {Action: "queue:job:run", BranchID: authz.BranchID(0)},
	})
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

func TestDecide_UnreadableServiceIdentity(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.ServiceAccountTokenPath = t.TempDir()
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	// The reason why the identity cannot be read stays in the error.
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.Empty(t, server.received())
}

func TestDecide_AnEmptyQuestionIsUnavailableAtEveryStage(t *testing.T) {
	t.Parallel()

	client := newClient(t, testConfig(t, "https://connection.example.com", &records{}))
	for _, features := range [][]string{nil, {authz.FeatureShadow}, enforced()} {
		q := question(features, ruleMustNotRun(t))
		q.Checks = nil
		decisions, err := client.Decide(context.Background(), q)
		require.ErrorIs(t, err, authz.ErrUnavailable, "%v", features)
		assert.Empty(t, decisions)
	}
}

// An answer names each action and only a refusal has a reason.
func TestAsk_AResultHoldsItsActionAndOnlyARefusalAReason(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `{"enforced":true,"results":[
			{"action":"queue:job:list","decision":"allow","deniedBy":"grants"},
			{"action":"scheduler:schedule:list","decision":"deny","deniedBy":"grants"}]}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	results, err := client.Ask(context.Background(), subject(),
		[]authz.Check{{Action: "queue:job:list"}, {Action: "scheduler:schedule:list"}})
	require.NoError(t, err)
	assert.Equal(t, []authz.Result{
		{Action: "queue:job:list", Allowed: true},
		{Action: "scheduler:schedule:list", DeniedBy: "grants"},
	}, results)
}

// The repeated call ends with the request, not with its own timeout.
func TestDecide_ACallerWhoLeavesEndsTheRepeatedCall(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, _ []byte, n int) {
		if n == 1 {
			respond(w, http.StatusServiceUnavailable, `{}`)

			return
		}
		cancel()
		<-r.Context().Done()
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Decide(ctx, question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, server.received(), 2)
}

// More than 100 checks are refused at every stage, so that a service sees it
// before its projects are enforced.
func TestDecide_RefusesMoreThanAHundredChecks(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))
	disabled, err := authz.Disabled(recorder)
	require.NoError(t, err)

	checks := make([]authz.Check, 101)
	for i := range checks {
		checks[i] = authz.Check{Action: "queue:job:list"}
	}

	for _, c := range []*authz.Client{client, disabled} {
		for _, features := range [][]string{nil, {authz.FeatureShadow}, enforced()} {
			q := question(features, ruleMustNotRun(t))
			q.Checks = checks
			decisions, err := c.Decide(context.Background(), q)
			require.ErrorIs(t, err, authz.ErrUnavailable, "%v", features)
			assert.Empty(t, decisions)
		}
	}
	results, err := client.Ask(context.Background(), subject(), checks)
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Nil(t, results)
	closeClient(t, client)

	assert.Empty(t, server.received())
	assert.Empty(t, recorder.all())

	results, err = newClient(t, testConfig(t, server.server.URL, recorder)).
		Ask(context.Background(), subject(), checks[:100])
	require.NoError(t, err)
	assert.Len(t, results, 100)
}

// A call whose answer decides is bounded by Timeout, not by ShadowTimeout.
func TestAsk_IsBoundedByTimeout(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		select {
		case <-r.Context().Done():
		case <-time.After(300 * time.Millisecond):
			answerAll(true, "allow")(w, r, body, n)
		}
	})
	checks := []authz.Check{{Action: "queue:job:list"}}

	cfg := testConfig(t, server.server.URL, &records{})
	cfg.Timeout, cfg.ShadowTimeout = 10*time.Second, 50*time.Millisecond
	_, err := newClient(t, cfg).Ask(context.Background(), subject(), checks)
	require.NoError(t, err)

	cfg.Timeout, cfg.ShadowTimeout = 50*time.Millisecond, 10*time.Second
	_, err = newClient(t, cfg).Ask(context.Background(), subject(), checks)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestNewClient_RequiresConfig(t *testing.T) {
	t.Parallel()

	changes := map[string]func(*authz.Config){
		"url":                     func(c *authz.Config) { c.ConnectionURL = "" },
		"url scheme":              func(c *authz.Config) { c.ConnectionURL = "connection.example.com" },
		"other scheme":            func(c *authz.Config) { c.ConnectionURL = "ftp://connection.example.com" },
		"url host":                func(c *authz.Config) { c.ConnectionURL = "https:///path" },
		"unparsable url":          func(c *authz.Config) { c.ConnectionURL = "http://[::1" },
		"negative timeout":        func(c *authz.Config) { c.Timeout = -time.Second },
		"negative shadow timeout": func(c *authz.Config) { c.ShadowTimeout = -time.Second },
		"negative concurrency":    func(c *authz.Config) { c.ShadowConcurrency = -1 },
		"timeout":                 func(c *authz.Config) { c.Timeout = 0 },
		"shadow timeout":          func(c *authz.Config) { c.ShadowTimeout = 0 },
		"concurrency":             func(c *authz.Config) { c.ShadowConcurrency = 0 },
		"recorder":                func(c *authz.Config) { c.Recorder = nil },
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

	// The checks at these places are refused, so that an answer at the wrong item
	// shows.
	refused := map[int]bool{0: true, 7: true, 8: true, 99: true}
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
	q.Checks = make([]authz.Check, 100)
	for i := range q.Checks {
		q.Checks[i] = authz.Check{Action: "vault:variable:list", BranchID: authz.BranchID(i + 1)}
	}

	decisions, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	require.Len(t, decisions, len(q.Checks))
	for i, decision := range decisions {
		assert.Equal(t, !refused[i], decision.Allowed, i)
	}
	assert.Len(t, server.received(), 1)
}

func TestDecide_AnErrorRefusesEveryCheck(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusInternalServerError, `{}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	q := question(enforced(), ruleMustNotRun(t))
	q.Checks = []authz.Check{{Action: "queue:job:list"}, {Action: "scheduler:schedule:list"}}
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

	const limit = 1 << 20
	body := `{"enforced":true,"results":[{"action":"stream:source:manage","decision":"allow"}]}`
	for length, tooLarge := range map[int]bool{limit: false, limit + 1: true} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, http.StatusOK, body+strings.Repeat(" ", length-len(body)))
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
		assert.Equal(t, !tooLarge, decision.Allowed, length)
		assert.Len(t, server.received(), 1, length)
		if !tooLarge {
			require.NoError(t, err)

			continue
		}
		require.ErrorIs(t, err, authz.ErrUnavailable)
	}
}

// The body of every answer is closed, so that its connection is free again.
func TestAsk_ClosesTheBodyOfTheAnswer(t *testing.T) {
	t.Parallel()

	var closed atomic.Int32
	cfg := testConfig(t, "https://connection.example.com", &records{})
	cfg.HTTPClient = &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
		body := &closeCounter{
			Reader: strings.NewReader(`{"enforced":true,"results":[{"action":"queue:job:list","decision":"allow"}]}`),
			closed: &closed,
		}

		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: req}, nil
	})}

	_, err := newClient(t, cfg).Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.NoError(t, err)
	assert.Equal(t, int32(1), closed.Load())
}

type closeCounter struct {
	io.Reader

	closed *atomic.Int32
}

func (c *closeCounter) Close() error {
	c.closed.Add(1)

	return nil
}

// An answer which breaks off keeps the reason in the error.
func TestAsk_AnAnswerWhichBreaksOffKeepsItsCause(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		w.Header().Set("Content-Length", "1000")
		respond(w, http.StatusOK, `{"enforced":true`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Equal(t, http.StatusOK, checkErr.Status)
}

func TestAsk_SendsStoredBranch(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{
		{Action: "vault:variable:list", BranchID: authz.BranchID(5), StoredBranch: true},
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"projectId":123,"clientIp":"203.0.113.7","checks":[
		{"action":"vault:variable:list","branchId":5,"storedBranch":true}]}`, server.received()[0].Body)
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
	require.Len(t, recorded, 100)
	for i, comparison := range recorded {
		assert.Equal(t, authz.OutcomeSwitchedOff, comparison.Outcome, i)
		assert.Equal(t, i%3 != 0, comparison.RuleAllowed, i)
	}
	assert.Empty(t, server.received())
}

func TestAsk_ABranchIDWhichIsNoneIsRefused(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for _, id := range []int{0, -1} {
		for _, stored := range []bool{false, true} {
			_, err := client.Ask(context.Background(), subject(), []authz.Check{
				{Action: "vault:variable:list", BranchID: authz.BranchID(id), StoredBranch: stored},
			})
			require.ErrorIs(t, err, authz.ErrUnavailable, id)
		}
	}
	assert.Empty(t, server.received())
}

// Only a refusal of Connection says that a project does not enforce the check: any other status is no answer.
func TestAsk_OnlyARefusalSaysNotEnforced(t *testing.T) {
	t.Parallel()

	for _, status := range []int{201, 202, 301, 302, 307} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, status, `{"code":"authz.projectNotEnforced"}`)
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: authz.ActionStreamSourceManage}})
		require.ErrorIs(t, err, authz.ErrUnavailable, status)
		assert.NotErrorIs(t, err, authz.ErrNotEnforced, status)
	}
}

// A check without an action, or one which calls a branch stored while it names none, is not sent.
func TestAsk_RefusesACheckWhichCannotBeAsked(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for name, check := range map[string]authz.Check{
		"no action":               {},
		"a stored branch of none": {Action: "vault:variable:list", StoredBranch: true},
	} {
		_, err := client.Ask(context.Background(), subject(), []authz.Check{check})
		require.ErrorIs(t, err, authz.ErrUnavailable, name)
	}
	assert.Empty(t, server.received())
}

// The path of the check is added to the address, so the address carries nothing which would take it in, and no user.
func TestNewClient_RefusesAnAddressWithMore(t *testing.T) {
	t.Parallel()

	for _, address := range []string{
		"https://user:s3cret@connection.example.com", "https://user@connection.example.com",
		"https://@connection.example.com", "https://connection.example.com?a=b", "https://connection.example.com?",
		"https://connection.example.com#part", "https://connection.example.com#",
	} {
		client, err := authz.NewClient(testConfig(t, address, &records{}))
		require.Error(t, err, address)
		assert.Nil(t, client, address)
		assert.NotContains(t, err.Error(), "s3cret", address)
	}

	newClient(t, testConfig(t, "https://connection.example.com/base/", &records{}))
}
