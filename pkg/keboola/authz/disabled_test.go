package authz_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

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

func TestDisabled_ACloseWhichGivesUpEndsTheRecords(t *testing.T) {
	t.Parallel()

	writing, release := make(chan struct{}), make(chan struct{})
	var written atomic.Int32
	client, err := authz.Disabled(authz.RecorderFunc(func(context.Context, authz.Comparison) {
		if written.Add(1) == 1 {
			close(writing)
			<-release
		}
	}))
	require.NoError(t, err)

	list := question(enforced(), ruleSays(true))
	list.Checks = []authz.Check{{Action: authz.ActionJobList}, {Action: authz.ActionScheduleList}}
	decided := make(chan error, 1)
	go func() {
		_, err := client.Decide(context.Background(), list)
		decided <- err
	}()
	<-writing

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, client.Close(ctx), context.DeadlineExceeded)

	close(release)
	require.NoError(t, <-decided)
	assert.Equal(t, int32(1), written.Load())
}

func TestDisabled_RecordsNothingAfterClose(t *testing.T) {
	t.Parallel()

	recorder := &records{}
	client, err := authz.Disabled(recorder)
	require.NoError(t, err)
	closeClient(t, client)

	// A second question and a second Close find the Client as free as the first.
	for range 2 {
		decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleSays(true)))
		require.NoError(t, err)
		assert.Equal(t, authz.Decision{Allowed: true, Source: authz.SourceRule}, decision)
		closeClient(t, client)
	}
	assert.Empty(t, recorder.all())
}

func TestDisabled_RecordsWithTheContextOfTheRequest(t *testing.T) {
	t.Parallel()

	type key struct{}

	var value any
	client, err := authz.Disabled(authz.RecorderFunc(func(ctx context.Context, _ authz.Comparison) {
		value = ctx.Value(key{})
	}))
	require.NoError(t, err)

	ctx := context.WithValue(context.Background(), key{}, "of the request")
	_, err = client.Decide(ctx, question(enforced(), ruleSays(true)))
	require.NoError(t, err)
	assert.Equal(t, "of the request", value)
	closeClient(t, client)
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
