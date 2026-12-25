package authz_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestShadow_RecordsOnlyWhatDiffers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		decision string
		rule     bool
		recorded bool
	}{
		{"both allow", "allow", true, false},
		{"both refuse", "deny", false, false},
		{"connection refuses", "deny", true, true},
		{"connection allows", "allow", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			server := newConnection(t, answerAll(false, tc.decision))
			recorder := &records{}
			client := newClient(t, testConfig(t, server.server.URL, recorder))

			q := question([]string{authz.FeatureShadow}, ruleSays(tc.rule))
			decision, err := decideOne(t, client, context.Background(), q)
			require.NoError(t, err)
			assert.Equal(t, authz.Decision{Allowed: tc.rule, Source: authz.SourceRule}, decision)

			closeClient(t, client)
			assert.Len(t, server.received(), 1)

			if !tc.recorded {
				assert.Empty(t, recorder.all())

				return
			}

			deniedBy := ""
			if tc.decision == "deny" {
				deniedBy = "userRole"
			}
			assert.Equal(t, []authz.Comparison{{
				Outcome:           authz.OutcomeDifference,
				ProjectID:         123,
				Action:            authz.ActionStreamSourceManage,
				RuleAllowed:       tc.rule,
				ConnectionAllowed: !tc.rule,
				DeniedBy:          deniedBy,
			}}, recorder.all())
		})
	}
}

// A record says what was asked and what each side decided.
func TestShadow_ARecordHoldsTheWholeCheck(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `{"enforced":false,"results":[`+
			`{"action":"queue:job:run","decision":"deny","deniedBy":"grants"}]}`)
	})
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))

	q := question([]string{authz.FeatureShadow}, ruleSays(true))
	q.Checks = []authz.Check{
		{Action: authz.ActionJobRun, BranchID: authz.BranchID(456), ComponentID: "keboola.ex-db-mysql"},
	}
	_, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	closeClient(t, client)

	assert.Equal(t, []authz.Comparison{{
		Outcome:           authz.OutcomeDifference,
		ProjectID:         123,
		Action:            authz.ActionJobRun,
		Branch:            authz.BranchID(456),
		ComponentID:       "keboola.ex-db-mysql",
		RuleAllowed:       true,
		ConnectionAllowed: false,
		DeniedBy:          "grants",
	}}, recorder.all())
}

func TestShadow_NoAnswerIsOnlyRecorded(t *testing.T) {
	t.Parallel()

	for _, status := range []int{401, 403, 500, 503} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, status, `{"code":"authz.subjectInvalid"}`)
		})
		recorder := &records{}
		client := newClient(t, testConfig(t, server.server.URL, recorder))

		decision, err := decideOne(t, client, context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
		require.NoError(t, err)
		assert.True(t, decision.Allowed)

		closeClient(t, client)
		assert.Len(t, server.received(), 1, "a comparison is not retried")
		recorded := recorder.all()
		require.Len(t, recorded, 1)
		assert.Equal(t, authz.OutcomeNoAnswer, recorded[0].Outcome)
		require.Error(t, recorded[0].Err)
		assert.NotContains(t, fmt.Sprintf("%+v", recorded[0]), userCredential)
	}
}

// The deadline of the call is not that of the record: a Recorder which honours
// its context must still be able to write that there was no answer. It gets the
// values of the request, also after the request has ended.
func TestShadow_ARecordIsWrittenWithTheContextOfTheRequest(t *testing.T) {
	t.Parallel()

	type key struct{}

	server := newConnection(t, func(_ http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		<-r.Context().Done()
	})
	type seen struct {
		err     error
		value   any
		outcome authz.Outcome
	}
	recorded := make(chan seen, 1)
	cfg := testConfig(t, server.server.URL, authz.RecorderFunc(func(ctx context.Context, c authz.Comparison) {
		recorded <- seen{ctx.Err(), ctx.Value(key{}), c.Outcome}
	}))
	cfg.ShadowTimeout = 100 * time.Millisecond
	client := newClient(t, cfg)

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), key{}, "of the request"))
	_, err := client.Decide(ctx, question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	cancel()

	assert.Equal(t, seen{nil, "of the request", authz.OutcomeNoAnswer}, <-recorded)
	closeClient(t, client)
}

// A skipped record and a record of a difference get the context of the request.
func TestShadow_EveryRecordGetsTheValuesOfTheRequest(t *testing.T) {
	t.Parallel()

	type key struct{}

	release := make(chan struct{})
	ok := answerAll(false, "deny")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		<-release
		ok(w, r, body, n)
	})
	var lock sync.Mutex
	values := map[authz.Outcome]any{}
	cfg := testConfig(t, server.server.URL, authz.RecorderFunc(func(ctx context.Context, c authz.Comparison) {
		lock.Lock()
		defer lock.Unlock()
		values[c.Outcome] = ctx.Value(key{})
	}))
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	ctx := context.WithValue(context.Background(), key{}, "of the request")
	for range 2 {
		_, err := client.Decide(ctx, question([]string{authz.FeatureShadow}, ruleSays(true)))
		require.NoError(t, err)
	}
	close(release)
	closeClient(t, client)

	lock.Lock()
	defer lock.Unlock()
	assert.Equal(t, map[authz.Outcome]any{
		authz.OutcomeSkipped: "of the request", authz.OutcomeDifference: "of the request",
	}, values)
}

func TestShadow_EveryCheckWithoutAnAnswerIsRecorded(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusInternalServerError, `{}`)
	})
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))

	q := question([]string{authz.FeatureShadow}, ruleSays(true))
	q.Checks = []authz.Check{{Action: authz.ActionJobList}, {Action: authz.ActionScheduleList}}
	_, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	closeClient(t, client)

	var actions []string
	for _, comparison := range recorder.all() {
		assert.Equal(t, authz.OutcomeNoAnswer, comparison.Outcome)
		actions = append(actions, comparison.Action)
	}
	assert.Equal(t, []string{authz.ActionJobList, authz.ActionScheduleList}, actions)
}

// Not parallel: it takes the output of the standard logger.
func TestShadow_NothingIsLoggedWithoutAPanic(t *testing.T) {
	var out syncBuffer
	previous := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(previous)

	server := newConnection(t, answerAll(false, "deny"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	closeClient(t, client)

	assert.Empty(t, out.String())
}

func TestShadow_TheRequestDoesNotWait(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	ok := answerAll(false, "deny")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		<-release
		ok(w, r, body, n)
	})
	recorder := &records{}
	cfg := testConfig(t, server.server.URL, recorder)
	cfg.ShadowTimeout = 10 * time.Second
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	// The request ends before the comparison does.
	ctx, cancel := context.WithCancel(context.Background())
	for range 2 {
		decision, err := decideOne(t, client, ctx, question([]string{authz.FeatureShadow}, ruleSays(true)))
		require.NoError(t, err)
		assert.True(t, decision.Allowed)
	}
	cancel()

	close(release)
	closeClient(t, client)

	outcomes := map[authz.Outcome]int{}
	for _, comparison := range recorder.all() {
		outcomes[comparison.Outcome]++
	}
	assert.Equal(t, map[authz.Outcome]int{authz.OutcomeDifference: 1, authz.OutcomeSkipped: 1}, outcomes)
}

func TestShadow_RecordsAnEnforcedAnswer(t *testing.T) {
	t.Parallel()

	for decision, deniedBy := range map[string]string{"allow": "", "deny": "grants"} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, http.StatusOK, `{"enforced":true,"results":[{"action":"stream:source:manage",`+
				`"decision":"`+decision+`","deniedBy":"`+deniedBy+`"}]}`)
		})
		recorder := &records{}
		client := newClient(t, testConfig(t, server.server.URL, recorder))

		_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
		require.NoError(t, err)
		closeClient(t, client)

		recorded := recorder.all()
		require.Len(t, recorded, 1, decision)
		assert.Equal(t, authz.OutcomeEnforcedInShadow, recorded[0].Outcome, decision)
		assert.Equal(t, decision == "allow", recorded[0].ConnectionAllowed, decision)
		assert.Equal(t, deniedBy, recorded[0].DeniedBy, decision)
	}
}

func TestShadow_UsesItsOwnTimeoutAndFreesItsPlace(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(_ http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		<-r.Context().Done()
	})
	recorded := make(chan authz.Comparison, 1)
	cfg := testConfig(t, server.server.URL, authz.RecorderFunc(func(_ context.Context, c authz.Comparison) {
		recorded <- c
	}))
	cfg.Timeout = time.Minute
	cfg.ShadowTimeout = 100 * time.Millisecond
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	for range 2 {
		// The place of the previous comparison is free a moment after its record,
		// until then a comparison is skipped.
		require.Eventually(t, func() bool {
			_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
			assert.NoError(t, err)

			return (<-recorded).Outcome == authz.OutcomeNoAnswer
		}, 10*time.Second, 10*time.Millisecond)
	}
	assert.Len(t, server.received(), 2)
}

func TestShadow_APanicOfASkippedRecordStaysInside(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	ok := answerAll(false, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		<-release
		ok(w, r, body, n)
	})
	var skipped atomic.Int32
	cfg := testConfig(t, server.server.URL, authz.RecorderFunc(func(context.Context, authz.Comparison) {
		skipped.Add(1)
		panic("recorder")
	}))
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	for range 2 {
		require.NotPanics(t, func() {
			_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
			require.NoError(t, err)
		})
	}
	assert.Equal(t, int32(1), skipped.Load())
	close(release)
	closeClient(t, client)
}

// A skipped comparison is recorded in the request itself. Close waits for that
// record too, and a Close which gave up lets no further one start.
func TestShadow_CloseDuringASkippedRecord(t *testing.T) {
	t.Parallel()

	answer := make(chan struct{})
	ok := answerAll(false, "deny")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		<-answer
		ok(w, r, body, n)
	})

	compared, writing, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var skipped atomic.Int32
	cfg := testConfig(t, server.server.URL, authz.RecorderFunc(func(_ context.Context, c authz.Comparison) {
		if c.Outcome != authz.OutcomeSkipped {
			close(compared)

			return
		}
		if skipped.Add(1) == 1 {
			close(writing)
			<-release
		}
	}))
	cfg.ShadowTimeout = 10 * time.Second
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)

	// The only place is taken, both checks of this request are skipped.
	list := question([]string{authz.FeatureShadow}, ruleSays(true))
	list.Checks = []authz.Check{{Action: authz.ActionJobList}, {Action: authz.ActionScheduleList}}
	decided := make(chan error, 1)
	go func() {
		_, err := client.Decide(context.Background(), list)
		decided <- err
	}()
	<-writing

	// The comparison in the background ends, so that only the skipped record
	// is left for Close to wait for.
	close(answer)
	<-compared

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Close(ctx), context.DeadlineExceeded)

	close(release)
	require.NoError(t, <-decided)
	closeClient(t, client)
	assert.Equal(t, int32(1), skipped.Load())
}

func TestShadow_AClosedClientComparesNothing(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(false, "deny"))
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))
	closeClient(t, client)

	decision, err := decideOne(t, client, context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	assert.True(t, decision.Allowed)

	closeClient(t, client)
	assert.Empty(t, server.received())
	assert.Empty(t, recorder.all())
}

func TestShadow_AMixedList(t *testing.T) {
	t.Parallel()

	// Connection refuses three checks, one in each part, of which the rule
	// allows two: the third the rule refuses too. Every other check it allows,
	// also those the rule refuses.
	refused := map[int]bool{7: true, 101: true, 204: true}
	server := newConnection(t, answerByBranch(nil, refused))
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))

	q := mixedList([]string{authz.FeatureShadow})
	decisions, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	// The caller may reuse its list as soon as it has the decisions.
	clear(q.Checks)
	closeClient(t, client)
	assertRuleDecisions(t, decisions)

	recorded := byBranch(t, recorder.all())
	for i := range 210 {
		ruleAllowed, connectionAllowed := i%3 != 0, !refused[i]
		comparison, found := recorded[i]
		require.Equal(t, ruleAllowed != connectionAllowed, found, i)
		if found {
			assert.Equal(t, authz.OutcomeDifference, comparison.Outcome, i)
			assert.Equal(t, ruleAllowed, comparison.RuleAllowed, i)
			assert.Equal(t, connectionAllowed, comparison.ConnectionAllowed, i)
		}
	}
}

func TestShadow_OneEnforcedPartMarksTheList(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerByBranch(map[int]bool{1: true}, nil))
	recorder := &records{}
	client := newClient(t, testConfig(t, server.server.URL, recorder))

	_, err := client.Decide(context.Background(), mixedList([]string{authz.FeatureShadow}))
	require.NoError(t, err)
	closeClient(t, client)

	recorded := byBranch(t, recorder.all())
	require.Len(t, recorded, 210)
	for i, comparison := range recorded {
		assert.Equal(t, authz.OutcomeEnforcedInShadow, comparison.Outcome, i)
	}
}

func TestShadow_EveryCheckOfASkippedListIsRecorded(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	ok := answerByBranch(nil, nil)
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		<-release
		ok(w, r, body, n)
	})
	recorder := &records{}
	cfg := testConfig(t, server.server.URL, recorder)
	cfg.ShadowTimeout = 10 * time.Second
	cfg.ShadowConcurrency = 1
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	_, err = client.Decide(context.Background(), mixedList([]string{authz.FeatureShadow}))
	require.NoError(t, err)

	recorded := byBranch(t, recorder.all())
	require.Len(t, recorded, 210)
	for i, comparison := range recorded {
		assert.Equal(t, authz.OutcomeSkipped, comparison.Outcome, i)
		assert.Equal(t, i%3 != 0, comparison.RuleAllowed, i)
	}

	close(release)
	closeClient(t, client)
}

func TestShadow_APanicOfTheCallIsRecordedAsNoAnswer(t *testing.T) {
	t.Parallel()

	recorder := &records{}
	cfg := testConfig(t, "https://connection.example.com", recorder)
	cfg.HTTPClient = &http.Client{Transport: panickingTransport{}}
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	closeClient(t, client)

	recorded := recorder.all()
	require.Len(t, recorded, 1)
	assert.Equal(t, authz.OutcomeNoAnswer, recorded[0].Outcome)
	require.ErrorIs(t, recorded[0].Err, authz.ErrUnavailable)
	assert.Contains(t, recorded[0].Err.Error(), "panicked with string")
	assert.NotContains(t, recorded[0].Err.Error(), userCredential)
}

// The logger is global, so this test does not run beside others.
func TestShadow_APanicOfTheRecorderIsLogged(t *testing.T) {
	var out syncBuffer
	previous := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(previous)

	server := newConnection(t, answerAll(false, "deny"))
	client := newClient(t, testConfig(t, server.server.URL, authz.RecorderFunc(
		func(context.Context, authz.Comparison) { panic(userCredential) },
	)))

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	closeClient(t, client)

	assert.Contains(t, out.String(), "authz: the recorder panicked with string")
	assert.NotContains(t, out.String(), userCredential)
}

// deadlineTransport keeps the deadline of each request it sends.
type deadlineTransport struct {
	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, _ := req.Context().Deadline()
	d.mu.Lock()
	d.deadlines = append(d.deadlines, deadline)
	d.mu.Unlock()

	return http.DefaultTransport.RoundTrip(req)
}

func TestShadow_OneDeadlineForAWholeList(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerByBranch(nil, nil))
	transport := &deadlineTransport{}
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Transport: transport}
	cfg.ShadowTimeout = time.Minute
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), mixedList([]string{authz.FeatureShadow}))
	require.NoError(t, err)
	closeClient(t, client)

	// A deadline of its own for each part would differ from part to part.
	transport.mu.Lock()
	defer transport.mu.Unlock()
	require.Len(t, transport.deadlines, 3)
	assert.False(t, transport.deadlines[0].IsZero())
	assert.Equal(t, transport.deadlines[0], transport.deadlines[1])
	assert.Equal(t, transport.deadlines[0], transport.deadlines[2])
}

func TestShadow_ACloseWhichGivesUpEndsTheComparisons(t *testing.T) {
	t.Parallel()

	ended := make(chan struct{})
	server := newConnection(t, func(_ http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		<-r.Context().Done()
		close(ended)
	})
	recorder := &records{}
	cfg := testConfig(t, server.server.URL, recorder)
	cfg.ShadowTimeout = time.Minute
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(server.received()) == 1 }, 10*time.Second, 10*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Close(ctx), context.DeadlineExceeded)

	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the call was not cancelled")
	}
	closeClient(t, client)
	assert.Empty(t, recorder.all())
}

// Connection answers an outsider deny by the role, enforced, at every stage. Such
// an answer is compared as any other: it does not say the project is enforced.
func TestShadow_ADenyByTheRoleIsNoSignOfEnforcement(t *testing.T) {
	t.Parallel()

	for _, ruleAllows := range []bool{true, false} {
		// A credential which is a part of the reason changes nothing.
		for _, credential := range []string{userCredential, "user"} {
			server := newConnection(t, answerAll(true, "deny"))
			recorder := &records{}
			client := newClient(t, testConfig(t, server.server.URL, recorder))

			q := question([]string{authz.FeatureShadow}, ruleSays(ruleAllows))
			q.Subject.Credential = authz.NewCredential(credential)
			_, err := client.Decide(context.Background(), q)
			require.NoError(t, err)
			closeClient(t, client)

			recorded := recorder.all()
			if !ruleAllows {
				assert.Empty(t, recorded, "both refuse")

				continue
			}
			require.Len(t, recorded, 1)
			assert.Equal(t, authz.OutcomeDifference, recorded[0].Outcome)
			assert.False(t, recorded[0].ConnectionAllowed)
			assert.Equal(t, "userRole", recorded[0].DeniedBy)
		}
	}
}
