package authz

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

// maxChecksPerCall is the number of checks every stack accepts in one call.
const maxChecksPerCall = 100

const (
	decisionAllow = "allow"
	decisionDeny  = "deny"
)

// Config of a Client. Every field without a note is required.
type Config struct {
	// ConnectionURL is the address of Connection, for example the internal one
	// of the stack.
	ConnectionURL string
	// ServiceAccountTokenPath is the projected Kubernetes ServiceAccount token
	// of the service. Empty means management.DefaultServiceAccountTokenPath.
	ServiceAccountTokenPath string
	// HTTPClient is optional. It is copied, and the copy follows no redirect.
	HTTPClient *http.Client
	// Timeout bounds one attempt of a call whose answer decides. Such a call is
	// tried twice on a timeout, a failure of the transport or HTTP 503.
	Timeout time.Duration
	// ShadowTimeout bounds a comparison. It is tried once.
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

	shadowSlots chan struct{}
	shadowLock  sync.Mutex
	shadowWait  sync.WaitGroup
	closed      bool
}

// Disabled is the Client of a service which has the check switched off: the
// rule of the service decides at every stage and no call is made.
func Disabled() *Client {
	return &Client{disabled: true}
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
	// which the HTTP client would carry along to the target of a redirect.
	httpClient := &http.Client{}
	if cfg.HTTPClient != nil {
		clientCopy := *cfg.HTTPClient
		httpClient = &clientCopy
	}
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	apiConfig := management.NewConfiguration()
	apiConfig.HTTPClient = httpClient
	apiConfig.Servers = management.ServerConfigurations{{URL: strings.TrimRight(cfg.ConnectionURL, "/")}}

	apiClient, err := management.NewAPIClientWithAuth(
		apiConfig, management.NewKeboolaServiceAccountAuth(cfg.ServiceAccountTokenPath),
	)
	if err != nil {
		return nil, err
	}

	return &Client{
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

// Question is one action of one request.
type Question struct {
	// ProjectFeatures are the features of the project of the request.
	ProjectFeatures []string
	Subject         Subject
	Check           Check
	// Rule is the rule of the service. It is not called in an enforced project.
	Rule func() bool
}

// Decision on a Question.
type Decision struct {
	Allowed bool
	// DeniedBy is the reason of a refusal by Connection, for logs. It may hold
	// a value this package does not know.
	DeniedBy string
	Source   Source
}

// Decide answers a Question according to the stage of the project.
//
// An error matches ErrUnavailable or ErrSubjectInvalid, except for a Question
// without a Rule. The Decision which comes with an error refuses.
func (c *Client) Decide(ctx context.Context, q Question) (Decision, error) {
	if q.Rule == nil {
		return Decision{}, errors.New("authz: Question.Rule is required")
	}

	stage := StageOf(q.ProjectFeatures)
	if c.disabled {
		stage = StageLegacy
	}

	switch stage {
	case StageEnforced:
		results, err := c.Ask(ctx, q.Subject, []Check{q.Check})
		if err != nil {
			return Decision{Source: SourceConnection}, err
		}

		return Decision{Allowed: results[0].Allowed, DeniedBy: results[0].DeniedBy, Source: SourceConnection}, nil
	case StageShadow:
		allowed := q.Rule()
		c.compare(ctx, q.Subject, q.Check, allowed)

		return Decision{Allowed: allowed, Source: SourceRule}, nil
	default:
		return Decision{Allowed: q.Rule(), Source: SourceRule}, nil
	}
}

// Result is the answer to one check.
type Result struct {
	Action   string
	Allowed  bool
	DeniedBy string
}

// Ask asks Connection about checks of a project whose stage is enforced, one
// Result per check in their order. Every check is answered or an error is
// returned. Decide is the way to ask where the stage is not known.
func (c *Client) Ask(ctx context.Context, subject Subject, checks []Check) ([]Result, error) {
	if c.disabled {
		return nil, unavailable("the check is switched off")
	}

	request, err := newRequest(subject, checks)
	if err != nil {
		return nil, err
	}

	results := make([]Result, 0, len(checks))
	for chunk := range slices.Chunk(checks, maxChecksPerCall) {
		request.Checks = chunk
		answer, err := c.call(ctx, subject.Credential, request, c.timeout)
		if isRetryable(ctx, err) {
			answer, err = c.call(ctx, subject.Credential, request, c.timeout)
		}
		if err != nil {
			return nil, err
		}

		// An answer for comparison only says that Connection does not hold the
		// project for enforced.
		if !answer.enforced {
			return nil, unavailable("the answer is not enforced")
		}

		results = append(results, answer.results...)
	}

	return results, nil
}

// newRequest validates what can be validated without Connection.
func newRequest(subject Subject, checks []Check) (management.AuthzCheckRequest, error) {
	request := management.AuthzCheckRequest{ProjectID: subject.ProjectID, ClientIP: subject.ClientIP, Checks: checks}

	if subject.ReceivedAssertion {
		// The service sees the address of the service which called it, not the
		// one of the user. Connection holds the address of the assertion.
		request.ClientIP = ""
	}

	switch {
	case len(checks) == 0:
		return request, unavailable("there is nothing to ask")
	case subject.ProjectID <= 0:
		return request, unavailable("the project is missing")
	case strings.TrimSpace(subject.Credential) == "":
		return request, unavailable("there is no credential to ask about")
	case request.ClientIP == "" && !subject.ReceivedAssertion:
		return request, unavailable("the address of the user is missing")
	}

	if request.ClientIP != "" {
		if _, err := netip.ParseAddr(request.ClientIP); err != nil {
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
	ctx context.Context, credential string, request management.AuthzCheckRequest, timeout time.Duration,
) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	response, httpResponse, err := c.api.Check(ctx).SubjectToken(credential).AuthzCheckRequest(request).Execute()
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
		return answer{}, statusError(status, err)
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

		results[i] = Result{Action: result.Action, Allowed: result.Decision == decisionAllow}
		if !results[i].Allowed {
			results[i].DeniedBy = result.DeniedBy
		}
	}

	return answer{enforced: *response.Enforced, results: results}, nil
}

// statusError maps an answer which is not HTTP 200 by its status and code.
func statusError(status int, err error) *Error {
	out := &Error{kind: ErrUnavailable, Status: status}

	var apiErr *management.GenericOpenAPIError
	if errors.As(err, &apiErr) {
		var body struct {
			Code        string `json:"code"`
			ExceptionID string `json:"exceptionId"`
		}
		if json.Unmarshal(apiErr.Body(), &body) == nil {
			out.Code, out.ExceptionID = body.Code, body.ExceptionID
		}
	}

	if status == http.StatusUnauthorized && out.Code == codeSubjectInvalid {
		out.kind = ErrSubjectInvalid
	}

	return out
}

// isRetryable reports a timeout, a failure of the transport or HTTP 503. The
// call changes nothing, so it is safe to repeat.
func isRetryable(ctx context.Context, err error) bool {
	var checkErr *Error
	if ctx.Err() != nil || !errors.As(err, &checkErr) {
		return false
	}

	transportFailed := checkErr.cause != nil && (checkErr.Status == 0 || checkErr.Status == http.StatusOK)

	return transportFailed || checkErr.Status == http.StatusServiceUnavailable
}
