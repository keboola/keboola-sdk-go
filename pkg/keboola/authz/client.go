package authz

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

// maxChecks is the number of checks every stack accepts in one call. A Question
// holds no more.
const maxChecks = 100

const tooManyChecks = "there are more than 100 checks"

// credentialPart is the shortest part of a credential which a value of Connection
// must not repeat. A shorter one would drop ordinary codes by chance. An encoded
// or changed credential is not recognised.
const credentialPart = 8

// maxCauseText is the longest text of a transport error which is searched for a
// credential and kept. It can quote a header of megabytes, and the search takes
// time with every byte of it.
const maxCauseText = 4 << 10

// maxIdleConnsPerHost is what a Client keeps open to Connection on the default
// transport, which keeps two and would open the others again and again.
const maxIdleConnsPerHost = 32

const (
	decisionAllow = "allow"
	decisionDeny  = "deny"
)

// Reasons of a refusal which a service may act on. Connection may give others,
// also ones this package does not know: such a reason is only a refusal.
const (
	// DeniedByUserRole is a refusal by the roles of the person, also of a person
	// who is not a member of the project.
	DeniedByUserRole = "userRole"
	// DeniedByGrants is a refusal by the grants of the person.
	DeniedByGrants = "grants"
)

// remoteValue is what a code, an id or a reason of Connection may look like to
// be kept. Anything else could carry a secret or break a line of a log.
var remoteValue = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Config of a Client. Every field without a note is required.
type Config struct {
	// ConnectionURL is the address of Connection, for example the internal one
	// of the stack, without a user, a query or a fragment.
	ConnectionURL string
	// ServiceAccountTokenPath is the projected Kubernetes ServiceAccount token
	// of the service. Empty means management.DefaultServiceAccountTokenPath.
	ServiceAccountTokenPath string
	// HTTPClient is optional. It is copied, and the copy follows no redirect,
	// keeps no cookies and has no timeout of its own. Without a Transport the
	// copy gets the default one with more idle connections per host.
	HTTPClient *http.Client
	// Timeout bounds one attempt of a call whose answer decides. Such a call is
	// tried twice on a timeout, a failure of the transport or HTTP 502, 503 or
	// 504.
	Timeout time.Duration
	// ShadowTimeout bounds a whole comparison.
	// No call of a comparison is repeated.
	ShadowTimeout time.Duration
	// ShadowConcurrency is the number of comparisons which may run at once. A
	// comparison above it is skipped and recorded as such.
	ShadowConcurrency int
	// Recorder receives what comparisons in Shadow found.
	Recorder Recorder
}

// Client asks Connection. Build one per service and Close it on shutdown.
type Client struct {
	address    string
	httpClient *http.Client
	identity   management.Auth
	// userAgent is the one of the other calls of package management.
	userAgent     string
	timeout       time.Duration
	shadowTimeout time.Duration
	recorder      Recorder
	disabled      bool
	// ownTransport is the clone of the default transport, which only this
	// Client uses. It is nil where the transport is shared with others.
	ownTransport *http.Transport

	// shadowStop is done when Close gave up waiting: running comparisons end.
	shadowStop  context.Context
	stopShadow  context.CancelFunc
	shadowSlots chan struct{}
	shadowLock  sync.Mutex
	shadowWait  sync.WaitGroup
	closed      bool
}

// Disabled is the Client of a service which has the check switched off: the
// rule of the service decides at every stage and no call is made. A decision of
// the rule in a project past Legacy is recorded as OutcomeSwitchedOff.
func Disabled(recorder Recorder) (*Client, error) {
	if recorder == nil {
		return nil, errors.New("authz: Recorder is required")
	}

	client := &Client{disabled: true, recorder: recorder}
	client.shadowStop, client.stopShadow = context.WithCancel(context.Background())

	return client, nil
}

// NewClient validates the config and creates a Client.
func NewClient(cfg Config) (*Client, error) {
	connectionURL, err := url.Parse(cfg.ConnectionURL)
	if err != nil || (connectionURL.Scheme != "http" && connectionURL.Scheme != "https") || connectionURL.Host == "" {
		return nil, errors.New("authz: ConnectionURL must be an http or https address")
	}
	// The path of the check is added at the end, which a query or a fragment would
	// take in, and a user would be sent as an Authorization header. An empty
	// fragment leaves no trace in the parsed address.
	if connectionURL.User != nil || connectionURL.RawQuery != "" || connectionURL.ForceQuery ||
		strings.Contains(cfg.ConnectionURL, "#") {
		return nil, errors.New("authz: ConnectionURL must have no user, query or fragment")
	}
	if cfg.Timeout <= 0 {
		return nil, errors.New("authz: Timeout must be positive")
	}
	if cfg.ShadowTimeout <= 0 {
		return nil, errors.New("authz: ShadowTimeout must be positive")
	}
	if cfg.ShadowConcurrency <= 0 {
		return nil, errors.New("authz: ShadowConcurrency must be positive")
	}
	if cfg.Recorder == nil {
		return nil, errors.New("authz: Recorder is required")
	}

	// The credential of the user and the identity of the service are headers
	// which the HTTP client would carry along to the target of a redirect. A
	// cookie jar would carry what one answer set into the question of another user.
	httpClient := &http.Client{}
	if cfg.HTTPClient != nil {
		clientCopy := *cfg.HTTPClient
		httpClient = &clientCopy
	}
	// A service may have put a RoundTripper of its own in the place of the
	// default transport, that one stays as it is.
	var ownTransport *http.Transport
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && httpClient.Transport == nil {
		ownTransport = transport.Clone()
		ownTransport.MaxIdleConnsPerHost = maxIdleConnsPerHost
		httpClient.Transport = ownTransport
	}
	httpClient.Jar = nil
	// Each call has its own deadline, the one of a given client must not cut it short.
	httpClient.Timeout = 0
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	shadowStop, stopShadow := context.WithCancel(context.Background())

	return &Client{
		ownTransport:  ownTransport,
		shadowStop:    shadowStop,
		stopShadow:    stopShadow,
		address:       strings.TrimRight(cfg.ConnectionURL, "/") + checkPath,
		httpClient:    httpClient,
		identity:      management.NewKeboolaServiceAccountAuth(cfg.ServiceAccountTokenPath),
		userAgent:     management.NewConfiguration().UserAgent,
		timeout:       cfg.Timeout,
		shadowTimeout: cfg.ShadowTimeout,
		recorder:      cfg.Recorder,
		shadowSlots:   make(chan struct{}, cfg.ShadowConcurrency),
	}, nil
}

// Source says who made a Decision.
type Source int

const (
	// SourceRule is the rule of the service. A refusal is answered as the
	// service answers it itself.
	SourceRule Source = iota
	// SourceConnection is the answer of Connection.
	SourceConnection
)

// Question is what one request wants to do.
type Question struct {
	// ProjectFeatures are the features of the project of the request.
	ProjectFeatures []string
	Subject         Subject
	// Checks are the actions of the request, at least one and at most 100.
	Checks []Check
	// Rule is the rule of the service for one check. It is not called where
	// Connection decides.
	Rule func(Check) bool
}

// Decision on one check of a Question.
type Decision struct {
	Allowed bool
	// DeniedBy is the reason of a refusal by Connection: DeniedByUserRole,
	// DeniedByGrants or another value, which is only a refusal. It is empty on
	// an allow.
	DeniedBy string
	Source   Source
}

// Decide answers a Question according to the stage of the project, one Decision
// per check in their order.
//
// An error matches ErrUnavailable or ErrSubjectInvalid, except for a Question
// without a Rule. The Decisions which come with an error all refuse.
func (c *Client) Decide(ctx context.Context, q Question) ([]Decision, error) {
	if q.Rule == nil {
		return nil, errors.New("authz: Question.Rule is required")
	}
	if len(q.Checks) == 0 {
		return nil, unavailable("there is nothing to ask")
	}
	// Refused at every stage, so that a service sees it before its projects are
	// enforced.
	if len(q.Checks) > maxChecks {
		return nil, unavailable(tooManyChecks)
	}

	stage := StageOf(q.ProjectFeatures)
	decisions := make([]Decision, len(q.Checks))

	if stage == StageEnforced && !c.disabled {
		results, err := c.Ask(ctx, q.Subject, q.Checks)
		for i := range decisions {
			decisions[i].Source = SourceConnection
			if err == nil {
				decisions[i].Allowed, decisions[i].DeniedBy = results[i].Allowed, results[i].DeniedBy
			}
		}

		return decisions, err
	}

	for i, check := range q.Checks {
		decisions[i] = Decision{Allowed: q.Rule(check), Source: SourceRule}
	}

	switch {
	case c.disabled && stage != StageLegacy:
		c.recordSwitchedOff(ctx, q.Subject, q.Checks, decisions)
	case !c.disabled && stage == StageShadow:
		c.compare(ctx, q.Subject, q.Checks, decisions)
	}

	return decisions, nil
}

// Result is the answer to one check. DeniedBy is as in Decision.
type Result struct {
	Action   string
	Allowed  bool
	DeniedBy string
}

// Ask asks Connection for a decision, one Result per check in their order. Every
// check is answered or an error is returned. It takes at most 100 checks, and a
// Client which is switched off answers nothing.
//
// Decide is the usual way, as it reads the stage of the project. A service which
// does not know the stage of a project may ask too: an error which matches
// ErrNotEnforced then says that Connection does not hold the project for
// enforced, so the rule of the service is what applies. Every other error is no
// answer, never a reason to use the rule.
func (c *Client) Ask(ctx context.Context, subject Subject, checks []Check) ([]Result, error) {
	if c.disabled {
		return nil, unavailable("the check is switched off")
	}

	results, _, err := c.ask(ctx, subject, checks, c.timeout, true)

	return results, err
}

// ask makes the call. One whose answer decides is repeated once and must be
// enforced; a comparison reports whether the answer was.
func (c *Client) ask(
	ctx context.Context, subject Subject, checks []Check, timeout time.Duration, deciding bool,
) ([]Result, bool, error) {
	request, err := newRequest(subject, checks)
	if err != nil {
		return nil, false, err
	}

	answer, err := c.call(ctx, subject.Credential, request, timeout)
	if deciding && ctx.Err() == nil && isRetryable(err) {
		answer, err = c.call(ctx, subject.Credential, request, timeout)
	}
	if err != nil {
		return nil, false, err
	}

	// An answer for comparison only says that Connection does not hold the
	// project for enforced.
	if deciding && !answer.enforced {
		notEnforced := unavailable("the answer is not enforced")
		notEnforced.notEnforced = true

		return nil, false, notEnforced
	}

	return answer.results, answer.enforced, nil
}

// newRequest validates what can be validated without Connection.
func newRequest(subject Subject, checks []Check) (checkRequest, error) {
	request := checkRequest{ProjectID: subject.ProjectID, ClientIP: subject.ClientIP, Checks: checks}
	if subject.ReceivedAssertion {
		// The service sees the address of the service which called it, not the
		// one of the user. Connection holds the address of the assertion.
		request.ClientIP = ""
	}

	for _, check := range checks {
		switch {
		case check.Action == "":
			return request, unavailable("a check names no action")
		case !check.BranchID.Valid():
			return request, unavailable("a branch id is not positive")
		case check.StoredBranch && check.BranchID.IsZero():
			return request, unavailable("a stored branch is not named")
		}
	}

	switch {
	case len(checks) == 0:
		return request, unavailable("there is nothing to ask")
	case len(checks) > maxChecks:
		return request, unavailable(tooManyChecks)
	case subject.ProjectID <= 0:
		return request, unavailable("the project is missing")
	case subject.Credential.isEmpty():
		return request, unavailable("there is no credential to ask about")
	case request.ClientIP == "" && !subject.ReceivedAssertion:
		return request, unavailable("the address of the user is missing")
	}

	if request.ClientIP != "" {
		// A zone is free text which ParseAddr accepts after an IPv6 address.
		if address, err := netip.ParseAddr(request.ClientIP); err != nil || address.Zone() != "" {
			return request, unavailable("the address of the user is not an IP address")
		}
	}

	return request, nil
}

type answer struct {
	enforced bool
	results  []Result
}

// call makes one attempt and checks that the answer fits the question.
func (c *Client) call(
	ctx context.Context, credential Credential, request checkRequest, timeout time.Duration,
) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	status, body, secrets, err := c.post(ctx, credential, request)
	switch {
	// Nothing was sent, so this is a failure of this process. The type of the
	// error does not say that, a transport may return an *Error too.
	case secrets == nil:
		return answer{}, err
	case status == 0:
		cause := harmless(err, secrets)

		return answer{}, &Error{kind: ErrUnavailable, reason: "no answer", cause: cause, transport: true}
	case err != nil:
		out := &Error{kind: ErrUnavailable, reason: "the answer cannot be read", Status: status}
		if !errors.Is(err, errTooLarge) {
			out.cause, out.transport = harmless(err, secrets), true
		}

		return answer{}, out
	case status != http.StatusOK:
		return answer{}, statusError(status, body, secrets)
	}

	// The message of a decoding error can quote the body, so it is not kept.
	var response checkResponse
	if json.Unmarshal(body, &response) != nil {
		return answer{}, &Error{kind: ErrUnavailable, reason: "the answer cannot be read", Status: status}
	}
	if response.Enforced == nil || len(response.Results) != len(request.Checks) {
		return answer{}, &Error{kind: ErrUnavailable, reason: "the answer does not fit the question", Status: status}
	}

	results := make([]Result, len(response.Results))
	for i, result := range response.Results {
		if result.Action != request.Checks[i].Action ||
			(result.Decision != decisionAllow && result.Decision != decisionDeny) {
			return answer{}, &Error{kind: ErrUnavailable, reason: "the answer does not fit the question", Status: status}
		}

		results[i] = Result{Action: request.Checks[i].Action, Allowed: result.Decision == decisionAllow}
		if !results[i].Allowed {
			results[i].DeniedBy = keep(result.DeniedBy, secrets)
			// The one reason which decides is compared as sent: a very short
			// credential can be a part of it, and keep would drop it then.
			if result.DeniedBy == DeniedByUserRole {
				results[i].DeniedBy = DeniedByUserRole
			}
		}
	}

	return answer{enforced: *response.Enforced, results: results}, nil
}

// harmless returns an error of the transport, nil included, unless its text is
// longer than maxCauseText or repeats a secret of the question: it can quote an
// answer which cannot be read. Of a dropped error stays the error of the context
// which it matches, so that a caller can still test for it.
func harmless(err error, secrets []string) error {
	if err == nil {
		return nil
	}

	text := err.Error()
	repeated := func(secret string) bool { return secret != "" && repeats(text, secret) }
	if len(text) <= maxCauseText && !slices.ContainsFunc(secrets, repeated) {
		return err
	}

	for _, contextError := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, contextError) {
			return contextError
		}
	}

	return nil
}

// keep returns a value of Connection which is safe to log, otherwise nothing:
// one which repeats none of the secrets the question was sent with.
func keep(value string, secrets []string) string {
	repeated := func(secret string) bool { return secret != "" && repeats(value, secret) }
	if !remoteValue.MatchString(value) || slices.ContainsFunc(secrets, repeated) {
		return ""
	}

	return value
}

// repeats reports that the value holds the whole credential or a part of it of
// credentialPart bytes, wherever in either of them. A value is shorter than many
// credentials, so a part is all it could repeat of one.
func repeats(value, secret string) bool {
	if strings.Contains(value, secret) {
		return true
	}

	for i := 0; i+credentialPart <= len(value); i++ {
		if strings.Contains(secret, value[i:i+credentialPart]) {
			return true
		}
	}

	return false
}

// statusError maps an answer which is not HTTP 200 by its status and code.
func statusError(status int, answer []byte, secrets []string) *Error {
	out := &Error{kind: ErrUnavailable, Status: status}

	var body struct {
		Code        string `json:"code"`
		ExceptionID string `json:"exceptionId"`
	}
	if json.Unmarshal(answer, &body) == nil {
		out.Code, out.ExceptionID = keep(body.Code, secrets), keep(body.ExceptionID, secrets)
		// The codes which decide are compared as sent: a very short
		// credential can be a part of one, and keep would drop it then.
		if body.Code == codeSubjectInvalid || body.Code == codeProjectNotEnforced {
			out.Code = body.Code
		}
	}

	if status == http.StatusUnauthorized && out.Code == codeSubjectInvalid {
		out.kind = ErrSubjectInvalid
	}
	// Only a refusal says it: a failure of the server is an outage, and a success
	// or a redirect with this code is no answer either, whatever code it carries.
	refused := status >= http.StatusBadRequest && status < http.StatusInternalServerError
	out.notEnforced = refused && out.Code == codeProjectNotEnforced

	return out
}

// isRetryable reports a timeout, a failure of the transport or HTTP 502, 503 or
// 504. The call changes nothing, so it is safe to repeat. A failure of this
// process, such as an identity which cannot be read, is none of these.
func isRetryable(err error) bool {
	var checkErr *Error
	if !errors.As(err, &checkErr) {
		return false
	}

	switch checkErr.Status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return checkErr.transport
	}
}
