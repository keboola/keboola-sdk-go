package keboola

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cenkalti/backoff/v5"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
	"github.com/keboola/keboola-sdk-go/v2/pkg/request"
)

// Bounds of the retry of a resolver call that fails transiently, see
// StorageTokenExchanger.resolve. With the defaults a call is made at most three
// times with 100 and 200 ms between them, so a persistent failure is reported
// after 300 ms at the latest.
const (
	exchangeMaxTries       = 3
	exchangeRetryBaseDelay = 100 * time.Millisecond
)

// StorageTokenExchanger exchanges Connection programmatic bearer tokens
// (kbc_at_* / kbc_pat_*) for legacy Storage tokens via Connection's internal
// auth-bridge resolver endpoint. Services use it to accept programmatic
// tokens on endpoints that authenticate with legacy Storage tokens.
//
// The resolver returns the legacy Storage token together with its full token
// detail — the same payload as the Storage API tokens/verify response
// (keboola/connection#7604) — so a single exchange call yields everything the
// usual VerifyTokenRequest would: StorageTokenExchangeResult.Token is a
// ready-to-use *Token (with Token.Token set to the legacy token), and callers
// can build a NewAuthorizedAPI from it without a follow-up verify round-trip.
//
// The exchanger authenticates itself to Connection with a management.Auth,
// typically management.NewKeboolaServiceAccountAuth — the service's projected
// Kubernetes ServiceAccount JWT mapped to the
// internal:auth-bridge:resolve-storage-token scope.
type StorageTokenExchanger struct {
	api *management.APIClient
	// retryBaseDelay is the first delay between resolver attempts, zero means
	// exchangeRetryBaseDelay. Unexported: only tests tune it.
	retryBaseDelay time.Duration
}

// StorageTokenExchangeResult is the outcome of a successful token exchange.
type StorageTokenExchangeResult struct {
	// StorageToken is the resolved legacy Storage token. Never log it.
	StorageToken string
	ProjectID    int
	// TokenID and UserID identify the resolved token for audit logging.
	TokenID string
	UserID  string
	// ExpiresAt is the raw expiration timestamp, nil for non-expiring tokens.
	ExpiresAt *string
	// Token is the full resolved token detail (the same payload the Storage API
	// tokens/verify returns), built directly from the resolver response with
	// Token.Token set to StorageToken. Because the resolver returns the detail
	// alongside the legacy token, callers can use it directly — e.g. to build a
	// NewAuthorizedAPI — without a follow-up VerifyTokenRequest.
	Token *Token
}

// StorageTokenExchangeError describes a failed token exchange.
// The message never contains token material.
type StorageTokenExchangeError struct {
	// StatusCode is the HTTP status returned by the resolver, 0 for
	// network/transport errors or a malformed resolver response (a 200 missing
	// storageToken/tokenDetail, or a token detail that fails to decode).
	StatusCode int
	// Code is the string code of Connection's refusal, for example
	// "manage.authBridge.roleTokenScopeRequired". Empty when the resolver sent
	// no parsable error body.
	Code string
	// Message is Connection's human-readable reason for the refusal, safe to
	// show to the caller. Empty when the resolver sent no parsable error body.
	Message string
	err     error
}

func (e *StorageTokenExchangeError) Error() string {
	if e.StatusCode == 0 {
		return fmt.Sprintf("storage token exchange failed: %s", e.err)
	}

	msg := fmt.Sprintf("storage token exchange failed: resolver returned status %d", e.StatusCode)
	switch {
	case e.Code != "" && e.Message != "":
		msg += fmt.Sprintf(" (%s): %s", e.Code, e.Message)
	case e.Code != "":
		msg += fmt.Sprintf(" (%s)", e.Code)
	case e.Message != "":
		msg += ": " + e.Message
	}

	return msg
}

func (e *StorageTokenExchangeError) Unwrap() error {
	return e.err
}

// ClientStatusCode maps the resolver error to the HTTP status a service
// should return to its caller: 400 invalid/missing project ID -> 400,
// 401 invalid subject token -> 401, 403 token cannot access project -> 403,
// anything else (5xx, timeout, network, malformed resolver response) -> 502.
func (e *StorageTokenExchangeError) ClientStatusCode() int {
	switch e.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		return e.StatusCode
	default:
		return http.StatusBadGateway
	}
}

// StorageTokenExchangerOption customizes the StorageTokenExchanger.
type StorageTokenExchangerOption func(c *management.Configuration)

// WithExchangerHTTPClient sets the HTTP client used for resolver calls.
func WithExchangerHTTPClient(client *http.Client) StorageTokenExchangerOption {
	return func(c *management.Configuration) {
		c.HTTPClient = client
	}
}

// NewStorageTokenExchanger creates a StorageTokenExchanger calling the
// resolver on the given Connection host (e.g. "https://connection.keboola.com").
func NewStorageTokenExchanger(
	connectionURL string,
	auth management.Auth,
	opts ...StorageTokenExchangerOption,
) (*StorageTokenExchanger, error) {
	if connectionURL == "" {
		return nil, fmt.Errorf("connection URL must not be empty")
	}
	if auth == nil {
		return nil, fmt.Errorf("auth must not be nil")
	}

	// Trim a trailing slash so the resolver path (which already starts with "/")
	// is not appended as a double slash, which can trigger redirects/routing
	// issues depending on the deployment.
	connectionURL = strings.TrimRight(connectionURL, "/")

	cfg := management.NewConfiguration()
	cfg.Servers = management.ServerConfigurations{{URL: connectionURL}}
	for _, opt := range opts {
		opt(cfg)
	}

	api, err := management.NewAPIClientWithAuth(cfg, auth)
	if err != nil {
		return nil, err
	}

	return &StorageTokenExchanger{api: api}, nil
}

// Exchange resolves a programmatic Connection bearer token (kbc_at_* /
// kbc_pat_*) to the legacy Storage token of the given project. An optional
// "Bearer " scheme prefix on the subject token is accepted.
//
// On success the resolver returns the legacy token together with its full
// token detail, so the result already carries a ready-to-use *Token — no
// follow-up VerifyTokenRequest is needed.
//
// A transient resolver failure (502, 503, 504 or a transport error such as a
// connection reset) is retried, see resolve.
//
// Failures are returned as *StorageTokenExchangeError — use its
// ClientStatusCode to map the failure to an HTTP response.
func (e *StorageTokenExchanger) Exchange(
	ctx context.Context,
	subjectToken string,
	projectID int,
) (*StorageTokenExchangeResult, error) {
	if !IsProgrammaticToken(subjectToken) {
		return nil, &StorageTokenExchangeError{
			StatusCode: http.StatusUnauthorized,
			err:        fmt.Errorf("subject token is not a programmatic Connection token"),
		}
	}

	response, err := e.resolve(ctx, subjectToken, projectID)
	if err != nil {
		return nil, err
	}

	// A 200 that lacks either the legacy token or a non-empty token detail (e.g.
	// a Connection deploy predating keboola/connection#7604) is an our-side
	// incident mapped to 502 — never echo the response, it may carry token
	// material. An empty object/array or null detail counts as missing.
	detailFields := map[string]json.RawMessage{}
	if response.StorageToken == "" ||
		json.Unmarshal(response.TokenDetail, &detailFields) != nil ||
		len(detailFields) == 0 {
		return nil, &StorageTokenExchangeError{
			err: fmt.Errorf("resolver response did not contain a storage token and its detail"),
		}
	}

	token := &Token{}
	if err := json.Unmarshal(response.TokenDetail, token); err != nil {
		return nil, &StorageTokenExchangeError{
			err: fmt.Errorf("resolver response token detail could not be decoded: %w", err),
		}
	}
	token.Token = response.StorageToken

	return &StorageTokenExchangeResult{
		StorageToken: response.StorageToken,
		ProjectID:    response.ProjectID,
		TokenID:      response.TokenID,
		UserID:       response.UserID,
		ExpiresAt:    response.ExpiresAt,
		Token:        token,
	}, nil
}

// resolve calls the resolver, retrying a transient failure: 502, 503, 504 or a
// transport error (connection reset, ...). The call is read-only, so a retry is
// safe. A load balancer in front of Connection can answer 503 for a request it
// never forwarded (the backend closed an idle keep-alive connection first), and
// a second attempt then succeeds.
//
// Everything else - 400, 401, 403, 404, 500 - is an answer the resolver gave on
// purpose, and a cancelled context means the caller gave up, so those fail
// without spending the backoff.
func (e *StorageTokenExchanger) resolve(
	ctx context.Context,
	subjectToken string,
	projectID int,
) (*management.AuthBridgeStorageTokenResolveResponse, error) {
	response, err := backoff.Retry(
		ctx,
		func() (*management.AuthBridgeStorageTokenResolveResponse, error) {
			return e.resolveOnce(ctx, subjectToken, projectID)
		},
		backoff.WithBackOff(e.newBackOff()),
		backoff.WithMaxTries(exchangeMaxTries),
	)
	if err == nil {
		return response, nil
	}

	// backoff returns the bare context error when the context ends after an
	// attempt or while it waits for the next one, and wraps a permanent error
	// that fails the last attempt.
	exchangeErr := &StorageTokenExchangeError{}
	if !errors.As(err, &exchangeErr) {
		exchangeErr = &StorageTokenExchangeError{err: err}
	}

	return nil, exchangeErr
}

// resolveOnce is a single attempt of resolve. A failure that is not transient
// is marked backoff.Permanent.
func (e *StorageTokenExchanger) resolveOnce(
	ctx context.Context,
	subjectToken string,
	projectID int,
) (*management.AuthBridgeStorageTokenResolveResponse, error) {
	response, httpResponse, err := e.api.AuthBridgeAPI().
		ResolveStorageToken(ctx).
		SubjectToken(subjectToken).
		AuthBridgeStorageTokenResolveRequest(management.AuthBridgeStorageTokenResolveRequest{ProjectID: projectID}).
		Execute()
	if httpResponse != nil && httpResponse.Body != nil {
		_ = httpResponse.Body.Close()
	}
	if err == nil {
		return response, nil
	}

	statusCode := 0
	if httpResponse != nil {
		statusCode = httpResponse.StatusCode
	}

	exchangeErr := &StorageTokenExchangeError{StatusCode: statusCode, err: err}
	exchangeErr.Code, exchangeErr.Message = parseResolverError(err)
	if !isTransientResolverStatus(statusCode) {
		return nil, backoff.Permanent(exchangeErr)
	}

	return nil, exchangeErr
}

// maxResolverMessageLength bounds the reason copied from a resolver error body.
const maxResolverMessageLength = 500

// parseResolverError reads Connection's error code and message from the body of
// a failed resolver call. Only these two fields are taken, the rest of the body
// is never exposed. A body that is not Connection's JSON error yields empty
// strings.
func parseResolverError(err error) (code, message string) {
	apiErr := &management.GenericOpenAPIError{}
	if !errors.As(err, &apiErr) {
		return "", ""
	}

	body := struct {
		Code    string `json:"code"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}{}
	if json.Unmarshal(apiErr.Body(), &body) != nil {
		return "", ""
	}

	message = body.Error
	if message == "" {
		message = body.Message
	}
	message = strings.TrimSpace(message)
	if len(message) > maxResolverMessageLength {
		// Cut at a rune boundary so a multi-byte character is never split.
		cut := maxResolverMessageLength
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut]
	}

	return body.Code, message
}

// isTransientResolverStatus reports whether a failed resolver call is worth a
// retry: 0 is a transport error, the rest are the gateway statuses.
func isTransientResolverStatus(statusCode int) bool {
	switch statusCode {
	case 0, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// newBackOff returns the delays between the resolver attempts: retryBaseDelay,
// then twice that, without jitter. The cap is the second delay, the last one
// exchangeMaxTries uses.
func (e *StorageTokenExchanger) newBackOff() backoff.BackOff {
	base := e.retryBaseDelay
	if base <= 0 {
		base = exchangeRetryBaseDelay
	}

	return request.RetryConfig{WaitTimeStart: base, WaitTimeMax: 2 * base}.NewBackoff()
}
