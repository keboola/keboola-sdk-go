package authz

import (
	"context"
)

// Outcome of a comparison in Shadow worth recording.
type Outcome string

const (
	// OutcomeDifference means Connection decides otherwise than the rule.
	OutcomeDifference Outcome = "difference"
	// OutcomeNoAnswer means the call gave no decision.
	OutcomeNoAnswer Outcome = "noAnswer"
	// OutcomeSkipped means no call was made, too many of them were running.
	OutcomeSkipped Outcome = "skipped"
)

// Comparison is a record of Shadow. It holds no credential.
type Comparison struct {
	Outcome     Outcome
	ProjectID   int
	Action      string
	Branch      Branch
	ComponentID string
	// RuleAllowed is the decision of the rule of the service, which applied.
	RuleAllowed bool
	// ConnectionAllowed and DeniedBy are set with OutcomeDifference.
	ConnectionAllowed bool
	DeniedBy          string
	// Err is set with OutcomeNoAnswer.
	Err error
}

// Recorder receives the comparisons which found something. A comparison whose
// sides agree is not recorded.
//
// It is called concurrently, with OutcomeSkipped from the request itself, so it
// must be safe for that and quick.
type Recorder interface {
	RecordAuthzComparison(ctx context.Context, comparison Comparison)
}

// RecorderFunc adapts a function to a Recorder.
type RecorderFunc func(ctx context.Context, comparison Comparison)

// RecordAuthzComparison implements Recorder.
func (f RecorderFunc) RecordAuthzComparison(ctx context.Context, comparison Comparison) {
	f(ctx, comparison)
}

// compare asks Connection in the background, so the request neither waits nor
// fails because of the comparison.
func (c *Client) compare(ctx context.Context, subject Subject, check Check, ruleAllowed bool) {
	ctx = context.WithoutCancel(ctx)
	comparison := Comparison{
		ProjectID:   subject.ProjectID,
		Action:      check.Action,
		Branch:      check.BranchID,
		ComponentID: check.ComponentID,
		RuleAllowed: ruleAllowed,
	}

	if c.start(func() { c.runComparison(ctx, subject, check, comparison) }) {
		return
	}

	defer ignorePanic()
	comparison.Outcome = OutcomeSkipped
	c.recorder.RecordAuthzComparison(ctx, comparison)
}

// start runs a comparison in the background. It returns false if too many are
// running. A closed Client runs nothing and returns true: there is nothing to
// record.
func (c *Client) start(comparison func()) bool {
	c.shadowLock.Lock()
	defer c.shadowLock.Unlock()

	if c.closed {
		return true
	}

	select {
	case c.shadowSlots <- struct{}{}:
		c.shadowWait.Go(func() {
			defer func() { <-c.shadowSlots }()
			defer ignorePanic()
			comparison()
		})

		return true
	default:
		return false
	}
}

func (c *Client) runComparison(ctx context.Context, subject Subject, check Check, comparison Comparison) {
	var result answer
	request, err := newRequest(subject, []Check{check})
	if err == nil {
		result, err = c.call(ctx, subject.Credential, request, c.shadowTimeout)
	}

	switch {
	case err != nil:
		comparison.Outcome, comparison.Err = OutcomeNoAnswer, err
	case result.results[0].Allowed != comparison.RuleAllowed:
		comparison.Outcome = OutcomeDifference
		comparison.ConnectionAllowed = result.results[0].Allowed
		comparison.DeniedBy = result.results[0].DeniedBy
	default:
		return
	}

	c.recorder.RecordAuthzComparison(ctx, comparison)
}

// ignorePanic keeps a comparison from ending the process of the service.
func ignorePanic() {
	_ = recover()
}

// Close stops new comparisons and waits for the running ones, up to the end of
// the context.
func (c *Client) Close(ctx context.Context) error {
	c.shadowLock.Lock()
	c.closed = true
	c.shadowLock.Unlock()

	done := make(chan struct{})
	go func() {
		c.shadowWait.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
