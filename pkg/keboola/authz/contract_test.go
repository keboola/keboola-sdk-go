package authz_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

type recordKey struct{}

// TestContract is the whole contract of Decide in one table: the state of the
// client, the stage, what Connection answers and what the rule says give the
// decision, the kind of the error, the number of calls and the record.
//
// Every row runs with one check and with two. Only the last check gets the
// answer of the row, the one before it gets the answer which fits the rule.
func TestContract(t *testing.T) {
	t.Parallel()

	const (
		on     = "on"
		off    = "switched off"
		closed = "closed"
	)
	type reply struct {
		status   int
		enforced string // the JSON of the field, empty leaves it out
		decision string
		deniedBy string
		code     string
		action   string // instead of the asked one
	}
	allow := reply{status: 200, enforced: "true", decision: "allow"}
	deny := reply{status: 200, enforced: "true", decision: "deny", deniedBy: "grants"}
	outsider := reply{status: 200, enforced: "true", decision: "deny", deniedBy: "userRole"}
	compared := func(r reply) reply { r.enforced = "false"; return r }

	shadow, legacy := []string{authz.FeatureShadow}, []string{"other"}
	rule, connection := authz.SourceRule, authz.SourceConnection
	unavailable, notEnforced, invalid := authz.ErrUnavailable, authz.ErrNotEnforced, authz.ErrSubjectInvalid

	rows := []struct {
		name     string
		client   string
		features []string
		reply    reply
		rule     bool
		allowed  bool
		source   authz.Source
		err      error
		calls    int
		record   authz.Outcome
	}{
		{"legacy, rule allows", on, legacy, allow, true, true, rule, nil, 0, ""},
		{"legacy, rule refuses", on, legacy, allow, false, false, rule, nil, 0, ""},
		{"legacy, off", off, legacy, allow, true, true, rule, nil, 0, ""},

		{"shadow, both allow", on, shadow, compared(allow), true, true, rule, nil, 1, ""},
		{"shadow, both refuse", on, shadow, compared(deny), false, false, rule, nil, 1, ""},
		{"shadow, connection refuses", on, shadow, compared(deny), true, true, rule, nil, 1, authz.OutcomeDifference},
		{"shadow, connection allows", on, shadow, compared(allow), false, false, rule, nil, 1, authz.OutcomeDifference},
		{"shadow, enforced allow", on, shadow, allow, true, true, rule, nil, 1, authz.OutcomeEnforcedInShadow},
		{"shadow, enforced deny", on, shadow, deny, false, false, rule, nil, 1, authz.OutcomeEnforcedInShadow},
		{"shadow, enforced deny, rule allows", on, shadow, deny, true, true, rule, nil, 1, authz.OutcomeEnforcedInShadow},
		{"shadow, outsider, rule allows", on, shadow, outsider, true, true, rule, nil, 1, authz.OutcomeDifference},
		{"shadow, outsider, rule refuses", on, shadow, outsider, false, false, rule, nil, 1, ""},
		{"shadow, 503", on, shadow, reply{status: 503}, true, true, rule, nil, 1, authz.OutcomeNoAnswer},
		{"shadow, 401", on, shadow, reply{status: 401, code: "authz.subjectInvalid"}, true, true, rule, nil, 1, authz.OutcomeNoAnswer},
		{"shadow, off", off, shadow, allow, true, true, rule, nil, 0, authz.OutcomeSwitchedOff},
		{"shadow, closed", closed, shadow, allow, true, true, rule, nil, 0, ""},

		{"enforced, allow", on, enforced(), allow, false, true, connection, nil, 1, ""},
		{"enforced, deny", on, enforced(), deny, true, false, connection, nil, 1, ""},
		{"enforced, outsider", on, enforced(), outsider, true, false, connection, nil, 1, ""},
		{"enforced, closed", closed, enforced(), allow, false, true, connection, nil, 1, ""},
		{"enforced, off", off, enforced(), deny, true, true, rule, nil, 0, authz.OutcomeSwitchedOff},
		{"enforced, not enforced", on, enforced(), compared(allow), true, false, connection, notEnforced, 1, ""},
		{"enforced, no enforced", on, enforced(), reply{status: 200, decision: "allow"}, true, false, connection, unavailable, 1, ""},
		{"enforced, unknown decision", on, enforced(), reply{status: 200, enforced: "true", decision: "maybe"}, true, false, connection, unavailable, 1, ""},
		{"enforced, another action", on, enforced(), reply{status: 200, enforced: "true", decision: "allow", action: "x"}, true, false, connection, unavailable, 1, ""},
		{"enforced, 201", on, enforced(), reply{status: 201, enforced: "true", decision: "allow"}, true, false, connection, unavailable, 1, ""},
		{"enforced, 400 not enforced", on, enforced(), reply{status: 400, code: "authz.projectNotEnforced"}, true, false, connection, notEnforced, 1, ""},
		{"enforced, 401 of the user", on, enforced(), reply{status: 401, code: "authz.subjectInvalid"}, true, false, connection, invalid, 1, ""},
		{"enforced, 401 of the service", on, enforced(), reply{status: 401, code: "other"}, true, false, connection, unavailable, 1, ""},
		{"enforced, 403", on, enforced(), reply{status: 403, code: "authz.subjectInvalid"}, true, false, connection, unavailable, 1, ""},
		{"enforced, 500", on, enforced(), reply{status: 500}, true, false, connection, unavailable, 1, ""},
		{"enforced, 500 with a code", on, enforced(), reply{status: 500, code: "authz.projectNotEnforced"}, true, false, connection, unavailable, 1, ""},
		{"enforced, 502", on, enforced(), reply{status: 502}, true, false, connection, unavailable, 2, ""},
		{"enforced, 503", on, enforced(), reply{status: 503}, true, false, connection, unavailable, 2, ""},
		{"enforced, 504", on, enforced(), reply{status: 504}, true, false, connection, unavailable, 2, ""},
	}

	for _, row := range rows {
		for _, length := range []int{1, 2} {
			name := row.name
			if length > 1 {
				name += ", two checks"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				last := length - 1
				lastID := last + 1
				server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, body []byte, _ int) {
					if row.reply.status > http.StatusCreated {
						respond(w, row.reply.status, `{"code":"`+row.reply.code+`"}`)

						return
					}

					var request struct {
						Checks []struct {
							Action   string `json:"action"`
							BranchID int    `json:"branchId"`
						} `json:"checks"`
					}
					_ = json.Unmarshal(body, &request)

					results := make([]map[string]string, len(request.Checks))
					for i, check := range request.Checks {
						results[i] = map[string]string{"action": check.Action, "decision": decisionOf(row.rule)}
						// Connection refuses an outsider the whole list.
						if check.BranchID == lastID || row.reply.deniedBy == authz.DeniedByUserRole {
							results[i]["decision"], results[i]["deniedBy"] = row.reply.decision, row.reply.deniedBy
							if row.reply.action != "" {
								results[i]["action"] = row.reply.action
							}
						}
					}
					answer := map[string]any{"results": results}
					if row.reply.enforced != "" {
						answer["enforced"] = json.RawMessage(row.reply.enforced)
					}
					out, _ := json.Marshal(answer)
					respond(w, row.reply.status, string(out))
				})

				var recorded []authz.Comparison
				values := map[any]bool{}
				lock := make(chan struct{}, 1)
				recorder := authz.RecorderFunc(func(ctx context.Context, comparison authz.Comparison) {
					lock <- struct{}{}
					recorded = append(recorded, comparison)
					values[ctx.Value(recordKey{})] = true
					// A record never gets a context which has ended.
					assert.NoError(t, ctx.Err())
					<-lock
				})
				client := newClient(t, testConfig(t, server.server.URL, recorder))
				if row.client == off {
					var err error
					client, err = authz.Disabled(recorder)
					require.NoError(t, err)
				}
				if row.client == closed {
					closeClient(t, client)
				}

				q := question(row.features, ruleSays(row.rule))
				q.Checks = make([]authz.Check, length)
				for i := range q.Checks {
					q.Checks[i] = authz.Check{Action: "queue:job:run", BranchID: authz.BranchID(i + 1), ComponentID: "c"}
				}
				decisions, err := client.Decide(context.WithValue(context.Background(), recordKey{}, "request"), q)
				closeClient(t, client)

				if row.err == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, row.err)
					assert.Equal(t, errors.Is(row.err, authz.ErrNotEnforced), errors.Is(err, authz.ErrNotEnforced))
				}
				require.Len(t, decisions, length)
				assert.Equal(t, row.allowed, decisions[last].Allowed)
				assert.Equal(t, row.source, decisions[last].Source)
				if row.err != nil {
					for i := range decisions {
						assert.False(t, decisions[i].Allowed, i)
					}
				}
				if row.source == connection && row.err == nil {
					assert.Equal(t, row.reply.deniedBy, decisions[last].DeniedBy)
				}
				assert.Len(t, server.received(), row.calls)

				var ofLast *authz.Comparison
				for i := range recorded {
					if recorded[i].Branch == authz.BranchID(lastID) {
						require.Nil(t, ofLast, "one record per check")
						ofLast = &recorded[i]
					}
				}
				if row.record == "" {
					assert.Empty(t, recorded)

					return
				}
				require.NotNil(t, ofLast)
				require.Equal(t, map[any]bool{"request": true}, values, "a record has the values of the request")
				require.Equal(t, row.record == authz.OutcomeNoAnswer, ofLast.Err != nil)
				want := authz.Comparison{
					Outcome: row.record, ProjectID: 123, Action: "queue:job:run", Branch: authz.BranchID(lastID),
					ComponentID: "c", RuleAllowed: row.rule, Err: ofLast.Err,
				}
				if row.record == authz.OutcomeDifference || row.record == authz.OutcomeEnforcedInShadow {
					want.ConnectionAllowed, want.DeniedBy = row.reply.decision == "allow", row.reply.deniedBy
				}
				assert.Equal(t, want, *ofLast)
			})
		}
	}
}

func decisionOf(allowed bool) string {
	if allowed {
		return "allow"
	}

	return "deny"
}
