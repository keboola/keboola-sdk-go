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
type Recorder interface {
	RecordAuthzComparison(ctx context.Context, comparison Comparison)
}

// RecorderFunc adapts a function to a Recorder.
type RecorderFunc func(ctx context.Context, comparison Comparison)

// RecordAuthzComparison implements Recorder.
func (f RecorderFunc) RecordAuthzComparison(ctx context.Context, comparison Comparison) {
	f(ctx, comparison)
}

func newComparison(subject Subject, check Check, ruleAllowed bool) Comparison {
	return Comparison{
		ProjectID:   subject.ProjectID,
		Action:      check.Action,
		Branch:      check.BranchID,
		ComponentID: check.ComponentID,
		RuleAllowed: ruleAllowed,
	}
}

// record gives a comparison to the Recorder. A panic of the Recorder stays here.
func (c *Client) record(ctx context.Context, comparison Comparison) {
	defer logPanic("the recorder")
	c.recorder.RecordAuthzComparison(ctx, comparison)
}

// recordSwitchedOff records the decisions of the rule in the request itself. A
// closed Client records nothing, and Close waits for a record being written.
func (c *Client) recordSwitchedOff(ctx context.Context, subject Subject, checks []Check, decisions []Decision) {
	c.shadowLock.Lock()
	if c.closed {
		c.shadowLock.Unlock()

		return
	}
	c.shadowWait.Add(1)
	c.shadowLock.Unlock()
	defer c.shadowWait.Done()

	for i, check := range checks {
		// Close gave up waiting, the service expects no record any more.
		if c.shadowStop.Err() != nil {
			return
		}
		comparison := newComparison(subject, check, decisions[i].Allowed)
		comparison.Outcome = OutcomeSwitchedOff
		c.record(ctx, comparison)
	}
}

// compare asks Connection in the background, so the request neither waits for
// the call nor fails because of it.
func (c *Client) compare(ctx context.Context, subject Subject, checks []Check, decisions []Decision) {
	ctx = context.WithoutCancel(ctx)
	checks = slices.Clone(checks)
	comparisons := make([]Comparison, len(checks))
	for i, check := range checks {
		comparisons[i] = newComparison(subject, check, decisions[i].Allowed)
	}

	c.start(
		func() { c.runComparison(ctx, subject, checks, comparisons) },
		func() {
			for _, comparison := range comparisons {
				// Close gave up waiting, the service expects no record any more.
				if c.shadowStop.Err() != nil {
					return
				}
				comparison.Outcome = OutcomeSkipped
				c.record(ctx, comparison)
			}
		},
	)
}

// start runs a comparison in the background, or skipped in the calling
// goroutine if too many are running. Close waits for both. A closed Client runs
// neither: there is nothing to record.
func (c *Client) start(comparison, skipped func()) {
	c.shadowLock.Lock()
	if c.closed {
		c.shadowLock.Unlock()

		return
	}

	select {
	case c.shadowSlots <- struct{}{}:
		c.shadowWait.Go(func() {
			defer func() { <-c.shadowSlots }()
			defer logPanic("a comparison")
			comparison()
		})
		c.shadowLock.Unlock()
	default:
		c.shadowWait.Add(1)
		c.shadowLock.Unlock()
		defer c.shadowWait.Done()

		skipped()
	}
}

func (c *Client) runComparison(ctx context.Context, subject Subject, checks []Check, comparisons []Comparison) {
	// A record is written with the context of the request, the call has a deadline.
	callCtx, cancel := context.WithTimeout(ctx, c.shadowTimeout)
	defer cancel()
	defer context.AfterFunc(c.shadowStop, cancel)()

	results, enforced, err := c.askForComparison(callCtx, subject, checks)

	for i, comparison := range comparisons {
		// The service is shutting down, it expects no record any more.
		if c.shadowStop.Err() != nil {
			return
		}

		if err != nil {
			comparison.Outcome, comparison.Err = OutcomeNoAnswer, err
			c.record(ctx, comparison)

			continue
		}

		switch {
		case enforced && !deniesByRole(results[i]):
			comparison.Outcome = OutcomeEnforcedInShadow
		case results[i].Allowed != comparison.RuleAllowed:
			comparison.Outcome = OutcomeDifference
		default:
			continue
		}

		comparison.ConnectionAllowed, comparison.DeniedBy = results[i].Allowed, results[i].DeniedBy
		c.record(ctx, comparison)
	}
}

// deniesByRole reports the answer which Connection gives as enforced at every
// stage to a person who is not a member of the project, so it says nothing about
// the stage.
func deniesByRole(result Result) bool {
	return !result.Allowed && result.DeniedBy == deniedByUserRole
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
// the context. Those still running then are cancelled and record nothing more.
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
		c.stopShadow()
		return ctx.Err()
	}
}
