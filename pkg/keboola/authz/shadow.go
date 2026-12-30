package authz

import (
	"context"
	"fmt"
	"log"
	"slices"
)

// Outcome is what a Comparison records.
type Outcome string

const (
	// OutcomeDifference means Connection decides otherwise than the rule.
	OutcomeDifference Outcome = "difference"
	// OutcomeNoAnswer means the call gave no decision.
	OutcomeNoAnswer Outcome = "noAnswer"
	// OutcomeSkipped means no call was made, too many of them were running.
	OutcomeSkipped Outcome = "skipped"
	// OutcomeEnforcedInShadow means Connection holds the project for enforced
	// while the features the service has say Shadow, so the rule still decides
	// where the answer should. It is recorded also when both agree. A refusal
	// because of the role of the user is no such sign, see deniesByRole.
	OutcomeEnforcedInShadow Outcome = "enforcedInShadow"
	// OutcomeSwitchedOff means the rule decided in a project past Legacy,
	// because the check is switched off.
	OutcomeSwitchedOff Outcome = "switchedOff"
)

// Comparison is a record about one check. It holds no credential.
type Comparison struct {
	Outcome     Outcome
	ProjectID   int
	Action      string
	Branch      Branch
	ComponentID string
	// RuleAllowed is the decision of the rule of the service, which applied.
	RuleAllowed bool
	// ConnectionAllowed and DeniedBy are set with OutcomeDifference and
	// OutcomeEnforcedInShadow.
	ConnectionAllowed bool
	DeniedBy          string
	// Err is set with OutcomeNoAnswer.
	Err error
}

// Recorder receives the comparisons which found something. A comparison of
// Shadow whose sides agree is not recorded.
//
// It is called concurrently, and with OutcomeSkipped and OutcomeSwitchedOff
// from the request itself, which waits for it. It must be safe for that and
// quick.
//
// Its context holds the values of the request. It ends when Close gives up
// waiting and, for a record written in the request itself, with the request. It
// is not to be used after the call returns.
type Recorder interface {
	RecordAuthzComparison(ctx context.Context, comparison Comparison)
}

// RecorderFunc adapts a function to a Recorder.
type RecorderFunc func(ctx context.Context, comparison Comparison)

// RecordAuthzComparison implements Recorder.
func (f RecorderFunc) RecordAuthzComparison(ctx context.Context, comparison Comparison) {
	f(ctx, comparison)
}

// newComparisons prepares one record per check.
func newComparisons(subject Subject, checks []Check, decisions []Decision, outcome Outcome) []Comparison {
	comparisons := make([]Comparison, len(checks))
	for i, check := range checks {
		comparisons[i] = Comparison{
			Outcome:     outcome,
			ProjectID:   subject.ProjectID,
			Action:      check.Action,
			Branch:      check.BranchID,
			ComponentID: check.ComponentID,
			RuleAllowed: decisions[i].Allowed,
		}
	}

	return comparisons
}

// record gives a comparison to the Recorder. A panic of the Recorder stays here.
func (c *Client) record(ctx context.Context, comparison Comparison) {
	defer logPanic("the recorder")
	c.recorder.RecordAuthzComparison(ctx, comparison)
}

// begin counts work which may write records, so that Close waits for it. It
// returns false on a closed Client, which records nothing. Every true needs one
// c.shadowWait.Done.
func (c *Client) begin() bool {
	c.shadowLock.Lock()
	defer c.shadowLock.Unlock()
	if c.closed {
		return false
	}
	c.shadowWait.Add(1)

	return true
}

// recordAll is the only way to the Recorder. After a Close which gave up
// waiting the service expects no record any more.
func (c *Client) recordAll(ctx context.Context, comparisons []Comparison) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A Recorder which waits for its context is released by the same Close.
	defer context.AfterFunc(c.shadowStop, cancel)()

	for _, comparison := range comparisons {
		if c.shadowStop.Err() != nil {
			return
		}
		c.record(ctx, comparison)
	}
}

// recordSwitchedOff records the decisions of the rule in the request itself.
func (c *Client) recordSwitchedOff(ctx context.Context, subject Subject, checks []Check, decisions []Decision) {
	if !c.begin() {
		return
	}
	defer c.shadowWait.Done()

	c.recordAll(ctx, newComparisons(subject, checks, decisions, OutcomeSwitchedOff))
}

// compare asks Connection in the background, so the request neither waits for
// the call nor fails because of it. If too many comparisons are running, it
// records in the request itself that this one is skipped.
func (c *Client) compare(ctx context.Context, subject Subject, checks []Check, decisions []Decision) {
	if !c.begin() {
		return
	}

	select {
	case c.shadowSlots <- struct{}{}:
		// The comparison and its records outlive the request.
		ctx := context.WithoutCancel(ctx)
		checks = slices.Clone(checks)
		// The answer says which outcome each of them has.
		comparisons := newComparisons(subject, checks, decisions, "")
		go func() {
			defer c.shadowWait.Done()
			defer func() { <-c.shadowSlots }()
			c.recordAll(ctx, c.found(ctx, subject, checks, comparisons))
		}()
	default:
		defer c.shadowWait.Done()
		c.recordAll(ctx, newComparisons(subject, checks, decisions, OutcomeSkipped))
	}
}

// found asks Connection and returns the comparisons which are worth a record.
func (c *Client) found(ctx context.Context, subject Subject, checks []Check, comparisons []Comparison) []Comparison {
	ctx, cancel := context.WithTimeout(ctx, c.shadowTimeout)
	defer cancel()
	defer context.AfterFunc(c.shadowStop, cancel)()

	results, enforced, err := c.askForComparison(ctx, subject, checks)

	var found []Comparison
	for i, comparison := range comparisons {
		switch {
		case err != nil:
			comparison.Outcome, comparison.Err = OutcomeNoAnswer, err
			found = append(found, comparison)

			continue
		case enforced && !deniesByRole(results[i]):
			comparison.Outcome = OutcomeEnforcedInShadow
		case results[i].Allowed != comparison.RuleAllowed:
			comparison.Outcome = OutcomeDifference
		default:
			continue
		}

		comparison.ConnectionAllowed, comparison.DeniedBy = results[i].Allowed, results[i].DeniedBy
		found = append(found, comparison)
	}

	return found
}

// deniesByRole reports the answer which Connection gives as enforced at every
// stage to a person who is not a member of the project, so it says nothing about
// the stage.
func deniesByRole(result Result) bool {
	return !result.Allowed && result.DeniedBy == DeniedByUserRole
}

// askForComparison turns a panic of the call, for example in the transport of
// the service, into a missing answer, so that it is recorded as one.
func (c *Client) askForComparison(
	ctx context.Context, subject Subject, checks []Check,
) (results []Result, enforced bool, err error) {
	defer func() {
		if value := recover(); value != nil {
			// The value of a panic can quote a header, only its type is kept.
			results, enforced, err = nil, false, unavailable(fmt.Sprintf("the call panicked with %T", value))
		}
	}()

	return c.ask(ctx, subject, checks, c.shadowTimeout, false)
}

// logPanic keeps a panic from ending the process of the service and says that it
// happened. It is called deferred. The value of the panic can quote a header, so
// only its type is logged.
func logPanic(where string) {
	if value := recover(); value != nil {
		log.Printf("authz: %s panicked with %T", where, value)
	}
}

// Close stops new comparisons and waits for the running ones, up to the end of
// the context. Those still running then are cancelled, as is the context of a
// Recorder, and record nothing more.
// The idle connections of a transport the Client made itself are closed. Calls
// whose answer decides still work after Close, and it does not wait for them.
func (c *Client) Close(ctx context.Context) error {
	if c.ownTransport != nil {
		defer c.ownTransport.CloseIdleConnections()
	}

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
		c.stopShadow()
		return ctx.Err()
	}
}
