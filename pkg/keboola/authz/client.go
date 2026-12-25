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

// maxChecksPerCall is the number of checks every stack accepts in one call.
const maxChecksPerCall = 100

// credentialPart is the shortest part of a credential which a value of Connection
// must not repeat. A shorter one would drop ordinary codes by chance.
const credentialPart = 8

// maxIdleConnsPerHost is what a Client keeps open to Connection on the default
// transport, which keeps two and would open the others again and again.
const maxIdleConnsPerHost = 32

const (
	decisionAllow = "allow"
	decisionDeny  = "deny"
	// deniedByUserRole is the reason of a refusal by the roles of the person,
	// also of a person who is not a member of the project.
	deniedByUserRole = "userRole"
)

// remoteValue is what a code, an id or a reason of Connection may look like to
// be kept. Anything else could carry a secret or break a line of a log.
var remoteValue = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Config of a Client. Every field without a note is required.
type Config struct {
	// ConnectionURL is the address of Connection, for example the internal one
	// of the stack.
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
	// ShadowTimeout bounds a whole comparison, all calls of a long list together.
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
	api           *management.AuthzAPIService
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

	apiConfig := management.NewConfiguration()
	apiConfig.HTTPClient = httpClient
	apiConfig.Servers = management.ServerConfigurations{{URL: strings.TrimRight(cfg.ConnectionURL, "/")}}

	apiClient, err := management.NewAPIClientWithAuth(
		apiConfig, serviceIdentity{management.NewKeboolaServiceAccountAuth(cfg.ServiceAccountTokenPath)},
	)
	if err != nil {
		return nil, err
	}

	shadowStop, stopShadow := context.WithCancel(context.Background())

	return &Client{
		ownTransport:  ownTransport,
		shadowStop:    shadowStop,
		stopShadow:    stopShadow,
		api:           apiClient.AuthzAPI(),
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
	// Checks are the actions of the request, at least one.
	Checks []Check
	// Rule is the rule of the service for one check. It is not called where
	// Connection decides.
	Rule func(Check) bool
}

// Decision on one check of a Question.
type Decision struct {
	Allowed bool
	// DeniedBy is the reason of a refusal by Connection, for logs. It may hold
	// a value this package does not know.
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

// Result is the answer to one check.
type Result struct {
	Action   string
	Allowed  bool
	DeniedBy string
}

// Ask asks Connection about checks of a project whose stage is enforced, one
// Result per check in their order. Every check is answered or an error is
// returned. Decide is the way to ask where the stage is not known. A Client
// which is switched off answers nothing.
func (c *Client) Ask(ctx context.Context, subject Subject, checks []Check) ([]Result, error) {
	if c.disabled {
		return nil, unavailable("the check is switched off")
	}

	results, _, err := c.ask(ctx, subject, checks, c.timeout, true)

	return results, err
}

// ask splits the checks into calls. A call whose answer decides is repeated
// once and must be enforced; a comparison reports whether any part was.
func (c *Client) ask(
	ctx context.Context, subject Subject, checks []Check, timeout time.Duration, deciding bool,
) ([]Result, bool, error) {
	request, err := newRequest(subject, checks)
	if err != nil {
		return nil, false, err
	}

	enforced := false
	results := make([]Result, 0, len(checks))
	for chunk := range slices.Chunk(checks, maxChecksPerCall) {
		request.Checks = chunk
		answer, err := c.call(ctx, subject.Credential, request, timeout)
		if deciding && isRetryable(ctx, err) {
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

		enforced = enforced || answer.enforced
		results = append(results, answer.results...)
	}

	return results, enforced, nil
}

// newRequest validates what can be validated without Connection.
func newRequest(subject Subject, checks []Check) (management.AuthzCheckRequest, error) {
	request := management.AuthzCheckRequest{ProjectID: subject.ProjectID, ClientIP: subject.ClientIP, Checks: checks}
	if subject.ReceivedAssertion {
		// The service sees the address of the service which called it, not the
		// one of the user. Connection holds the address of the assertion.
		request.ClientIP = ""
	}

	for _, check := range checks {
		if !check.BranchID.Valid() {
			return request, unavailable("a branch id is not positive")
		}
	}

	switch {
	case len(checks) == 0:
		return request, unavailable("there is nothing to ask")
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
	ctx context.Context, credential Credential, request management.AuthzCheckRequest, timeout time.Duration,
) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	response, httpResponse, err := c.api.Check(ctx).
		SubjectToken(credential.reveal()).AuthzCheckRequest(request).Execute()
	if httpResponse != nil && httpResponse.Body != nil {
		defer func() { _ = httpResponse.Body.Close() }()
	}

	status := 0
	if httpResponse != nil {
		status = httpResponse.StatusCode
	}

	switch {
	case status == 0:
		return answer{}, &Error{kind: ErrUnavailable, reason: "no answer", cause: err}
	case status != http.StatusOK:
		return answer{}, statusError(status, err, credential)
	case err != nil:
		out := &Error{kind: ErrUnavailable, reason: "the answer cannot be read", Status: status}
		// The message of a decoding error can quote the body, only a failure of
		// the transport is kept as the cause.
		var decodeErr *management.GenericOpenAPIError
		if !errors.As(err, &decodeErr) {
			out.cause = err
		}

		return answer{}, out
	case response == nil || response.Enforced == nil || len(response.Results) != len(request.Checks):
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
			results[i].DeniedBy = keep(result.DeniedBy, credential)
			// The one reason which decides is compared as sent: a very short
			// credential can be a part of it, and keep would drop it then.
			if result.DeniedBy == deniedByUserRole {
				results[i].DeniedBy = deniedByUserRole
			}
		}
	}

	return answer{enforced: *response.Enforced, results: results}, nil
}

// keep returns a value of Connection which is safe to log, otherwise nothing.
func keep(value string, credential Credential) string {
	secret := management.BearerValue(credential.reveal())
	if !remoteValue.MatchString(value) || (secret != "" && repeats(value, secret)) {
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
func statusError(status int, err error, credential Credential) *Error {
	out := &Error{kind: ErrUnavailable, Status: status}

	var apiErr *management.GenericOpenAPIError
	if errors.As(err, &apiErr) {
		var body struct {
			Code        string `json:"code"`
			ExceptionID string `json:"exceptionId"`
		}
		if json.Unmarshal(apiErr.Body(), &body) == nil {
			out.Code, out.ExceptionID = keep(body.Code, credential), keep(body.ExceptionID, credential)
			// The codes which decide are compared as sent: a very short
			// credential can be a part of one, and keep would drop it then.
			if body.Code == codeSubjectInvalid || body.Code == codeProjectNotEnforced {
				out.Code = body.Code
			}
		}
	}

	if status == http.StatusUnauthorized && out.Code == codeSubjectInvalid {
		out.kind = ErrSubjectInvalid
	}
	// A failure of the server is an outage, whatever code it carries.
	out.notEnforced = status < http.StatusInternalServerError && out.Code == codeProjectNotEnforced

	return out
}

// isRetryable reports a timeout, a failure of the transport or HTTP 502, 503 or
// 504. The call changes nothing, so it is safe to repeat.
func isRetryable(ctx context.Context, err error) bool {
	var checkErr *Error
	if ctx.Err() != nil || !errors.As(err, &checkErr) {
		return false
	}

	transportFailed := checkErr.cause != nil && (checkErr.Status == 0 || checkErr.Status == http.StatusOK) &&
		!isLocal(checkErr.cause)

	switch checkErr.Status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return transportFailed
	}
}

// identityError is a failure to sign in as the service, before anything is sent.
type identityError struct{ error }

func (e identityError) Unwrap() error {
	return e.error
}

// serviceIdentity marks the failures of the identity of the service. The
// identity retries what can pass by itself on its own.
type serviceIdentity struct{ auth management.Auth }

// AuthHeaders implements management.Auth.
func (s serviceIdentity) AuthHeaders() (map[string]string, error) {
	headers, err := s.auth.AuthHeaders()
	if err != nil {
		return nil, identityError{err}
	}

	return headers, nil
}

// isLocal reports a failure which happened in this process, so that the same call
// would fail the same way again.
func isLocal(err error) bool {
	var identityErr identityError
	var apiErr *management.GenericOpenAPIError

	return errors.As(err, &identityErr) || errors.As(err, &apiErr)
}
