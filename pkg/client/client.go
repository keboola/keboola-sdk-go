// Package client provides support for sending requests defined by the request package.
//
// Client is a default implementation of the request.Sender interface.
// Client is based on the standard net/http package and contains retry and tracing/telemetry support.
// It is easy to implement your custom HTTP client, by implementing request.Sender interface.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v5"
	otelMetric "go.opentelemetry.io/otel/metric"
	otelTrace "go.opentelemetry.io/otel/trace"

	"github.com/keboola/keboola-sdk-go/v2/pkg/client/counter"
	"github.com/keboola/keboola-sdk-go/v2/pkg/client/decode"
	"github.com/keboola/keboola-sdk-go/v2/pkg/client/trace"
	"github.com/keboola/keboola-sdk-go/v2/pkg/client/trace/otel"
	"github.com/keboola/keboola-sdk-go/v2/pkg/request"
)

const (
	RetryAttemptContextKey = ContextKey("retryAttempt")
	traceAppName           = "github.com/keboola/keboola-sdk-go/v2"
	// ProjectIDHeader names the project of a request authorized by a bearer, which is not bound to a project itself.
	// The Client does not carry it along a redirect to another host.
	ProjectIDHeader = "X-KBC-ProjectId"
	// maxRedirects is the limit net/http applies when no CheckRedirect is set.
	maxRedirects = 10
)

type ContextKey string

// ErrRedirectNotFollowed is the error of a request that was redirected by a Client set WithoutRedirects. The error
// returned is a *RedirectError, which wraps it.
var ErrRedirectNotFollowed = errors.New("redirects are not followed")

// RedirectError is the error of a redirect a Client set WithoutRedirects did not follow.
type RedirectError struct {
	// StatusCode is the status of the redirect answer.
	StatusCode int
}

func (e *RedirectError) Error() string {
	return fmt.Sprintf("%s (HTTP %d)", ErrRedirectNotFollowed, e.StatusCode)
}

func (e *RedirectError) Unwrap() error { return ErrRedirectNotFollowed }

// Client is a default and configurable implementation of the Sender interface by Go native http.Client.
// It supports retry and tracing/telemetry.
type Client struct {
	tracer         otelTrace.Tracer
	transport      http.RoundTripper
	baseURL        *url.URL
	header         http.Header
	retry          request.RetryConfig
	traceFactories []trace.Factory
	// maxResponseBytes caps the decoded response body, 0 is no cap.
	maxResponseBytes int64
	// noRedirects makes a redirect an error instead of a request to another URL.
	noRedirects bool
}

// New creates new HTTP Client.
func New() Client {
	c := Client{transport: DefaultTransport(), header: make(http.Header), retry: request.DefaultRetry()}
	c.header.Set("User-Agent", "keboola-sdk-go")
	c.header.Set("Accept-Encoding", "gzip, br")
	return c
}

// WithBaseURL returns a clone of the Client with base url set.
func (c Client) WithBaseURL(baseURLStr string) Client {
	baseURL, err := url.Parse(baseURLStr)
	if err != nil {
		panic(fmt.Errorf(`base url "%s" is not valid: %w`, baseURLStr, err))
	}
	// Normalize base URL, so r.baseURL.ResolveReference(...) will work
	baseURL.Path = strings.TrimRight(baseURL.Path, "/") + "/"
	c.baseURL = baseURL
	return c
}

// WithUserAgent returns a clone of the Client with user agent set.
func (c Client) WithUserAgent(v string) Client {
	c.header.Set("User-Agent", v)
	return c
}

// WithHeader returns a clone of the Client with common header set.
func (c Client) WithHeader(key, value string) Client {
	c.header = c.header.Clone()
	c.header.Set(key, value)
	return c
}

// WithHeaders returns a clone of the Client with common headers set.
func (c Client) WithHeaders(headers map[string]string) Client {
	c.header = c.header.Clone()
	for k, v := range headers {
		c.header.Set(k, v)
	}
	return c
}

// WithTransport returns a clone of the Client with a HTTP transport set.
func (c Client) WithTransport(transport http.RoundTripper) Client {
	if transport == nil || transport == http.RoundTripper(nil) {
		panic(fmt.Errorf("transport cannot be nil"))
	}
	c.transport = transport
	return c
}

// WithRetry returns a clone of the Client with retry config set.
// This sets the default retry configuration for all requests sent by this client.
// Individual requests can override this using APIRequest.WithRetry().
func (c Client) WithRetry(retry request.RetryConfig) Client {
	c.retry = retry
	return c
}

// WithMaxResponseBytes returns a clone of the Client that fails a request whose response body, after the content
// decoding, is larger than limit bytes. The error wraps *http.MaxBytesError. It bounds what a caller that talks to a
// service it cannot fully trust reads into memory. Zero or a negative limit means no cap.
func (c Client) WithMaxResponseBytes(limit int64) Client {
	c.maxResponseBytes = limit
	return c
}

// WithoutRedirects returns a clone of the Client that does not follow redirects: a redirect is an error that wraps
// ErrRedirectNotFollowed. A redirect would send the request, with its headers, to another URL, and the headers of a
// request to an internal service can carry credentials.
func (c Client) WithoutRedirects() Client {
	c.noRedirects = true
	return c
}

// WithTelemetry enables OpenTelemetry tracing and metrics.
func (c Client) WithTelemetry(tracerProvider otelTrace.TracerProvider, meterProvider otelMetric.MeterProvider, opts ...otel.Option) Client {
	if tracerProvider == nil && meterProvider == nil {
		return c
	}
	if tracerProvider != nil {
		c.tracer = tracerProvider.Tracer(traceAppName)
	}
	return c.AndTrace(otel.NewTrace(tracerProvider, meterProvider, opts...))
}

// AndTrace returns a clone of the Client with Trace hooks added.
// The last registered hook is executed first.
func (c Client) AndTrace(fn trace.Factory) Client {
	c.traceFactories = append(c.traceFactories, fn)
	return c
}

// Tracer returns registered tracer, if any.
func (c Client) Tracer() otelTrace.Tracer {
	return c.tracer
}

// Send method sends HTTP request and returns HTTP response, it implements the Sender interface.
func (c Client) Send(ctx context.Context, reqDef request.HTTPRequest) (res *http.Response, result any, err error) {
	// Method cannot be called on an empty value
	if c.transport == nil {
		panic(fmt.Errorf("client value is not initialized"))
	}

	// If method or url is not set, panic occurs. So we get these values first.
	method := reqDef.Method()
	reqURL := reqDef.URL()

	// Convert to absolute url
	if c.baseURL != nil && !reqURL.IsAbs() {
		reqURL = c.baseURL.ResolveReference(reqURL)
	}
	if err != nil {
		return nil, nil, err
	}

	// Init trace
	var tc *trace.ClientTrace
	for _, fn := range c.traceFactories {
		oldTrace := tc
		ctx, tc = fn(ctx, reqDef.WithURLValue(reqURL))
		tc.Compose(oldTrace)
	}

	// Set query parameters
	reqURL.RawQuery = reqDef.QueryParams().Encode()

	// Replace path parameters
	for k, v := range reqDef.PathParams() {
		reqURL.Path = strings.ReplaceAll(reqURL.Path, "{"+k+"}", url.PathEscape(v))
	}

	// Create request
	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), nil)
	if err != nil {
		return nil, nil, err
	}

	// Global headers
	for k, values := range c.header {
		for _, v := range values {
			req.Header.Set(k, v)
		}
	}

	// Request headers
	for k, values := range reqDef.RequestHeader() {
		req.Header.Del(k) // clear global values
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}

	// Body
	if reqDef.RequestBody() != nil {
		// GetBody factory is used for requests when a redirect/retry requires reading the body more than once.
		req.GetBody = func() (io.ReadCloser, error) {
			if body, err := requestBody(reqDef); err == nil {
				return body, nil
			} else {
				return nil, fmt.Errorf(`request %s "%s": cannot prepare request body: %w`, req.Method, req.URL.String(), err)
			}
		}
		req.Body, err = req.GetBody()
		if err != nil {
			return nil, nil, err
		}
	}

	// Get retry config: use per-request override if available, otherwise use client default.
	retryConfig := c.retry
	if override, ok := request.RetryConfigFromContext(ctx); ok {
		if rc, ok := override.(*request.RetryConfig); ok {
			retryConfig = *rc
		}
	}

	// Setup native client
	nativeClient := http.Client{
		Timeout:   retryConfig.TotalRequestTimeout,
		Transport: roundTripper{retry: retryConfig, trace: tc, wrapped: c.transport}, // wrapped transport for trace/retry
	}
	nativeClient.CheckRedirect = keepProjectOnTheSameHost
	if c.noRedirects {
		nativeClient.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
			// The redirect answer is the response that made the next request.
			return &RedirectError{StatusCode: req.Response.StatusCode}
		}
	}

	// Send request
	startedAt := time.Now()
	res, err = nativeClient.Do(req) //nolint:gosec

	// Trace request processed (defer!)
	if tc != nil && tc.RequestProcessed != nil {
		defer func() {
			tc.RequestProcessed(result, err)
		}()
	}

	// Handle send error
	if err != nil {
		return nil, nil, handleSendError(startedAt, c.retry.TotalRequestTimeout, req, err)
	}

	// Parse body
	if res != nil && res.Body != nil && res.Body != http.NoBody {
		// Trace BodyParseStart
		if tc != nil && tc.BodyParseStart != nil {
			tc.BodyParseStart(res)
		}

		// Parse
		var parseError error
		result, err, parseError = handleResponseBody(res, reqDef.ResultDef(), reqDef.ErrorDef(), c.maxResponseBytes)

		// Trace BodyParseDone
		if tc != nil && tc.BodyParseDone != nil {
			tc.BodyParseDone(res, result, err, parseError)
		}

		// Handle unexpected error
		if parseError != nil {
			err = fmt.Errorf(`cannot process response body %s "%s": %w`, req.Method, req.URL.String(), parseError)
		}
	}

	// Generic HTTP error
	if err == nil && res.StatusCode > 399 {
		return res, nil, fmt.Errorf(`request %s "%s" failed: %d %s`, req.Method, req.URL.String(), res.StatusCode, http.StatusText(res.StatusCode))
	}

	return res, result, err
}

// keepProjectOnTheSameHost is the CheckRedirect of a Client that follows redirects. net/http copies the headers of
// the first request to every next one, and of those it drops only the credentials it knows itself.
func keepProjectOnTheSameHost(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}

	first := via[0].URL
	if req.URL.Host != first.Host || (first.Scheme == "https" && req.URL.Scheme != "https") {
		req.Header.Del(ProjectIDHeader)
	}

	return nil
}

func requestBody(r request.HTTPRequest) (io.ReadCloser, error) {
	contentType := r.RequestHeader().Get("Content-Type")
	body := r.RequestBody()
	if v, ok := body.(string); ok {
		return io.NopCloser(strings.NewReader(v)), nil
	}
	if v, ok := body.([]byte); ok {
		return io.NopCloser(bytes.NewReader(v)), nil
	}
	if v, ok := body.(io.ReadSeekCloser); ok {
		// io.ReadSeekCloser stream
		if _, err := v.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		return v, nil
	}
	if v, ok := body.(io.ReadSeeker); ok {
		// io.ReadSeeker stream
		if _, err := v.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		return io.NopCloser(v), nil
	}
	if body != nil && isJSONContentType(contentType) {
		// Json body
		c, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf(`cannot encode JSON body: %w`, err)
		}
		return io.NopCloser(bytes.NewReader(c)), nil
	}
	if body == nil {
		// empty body
		return nil, nil
	}
	// unsupported body
	return nil, fmt.Errorf(`unsupported request body type "%T", to encode body as JSON please specify content-type header`, body)
}

// cappedBody remembers that the cap of Client.WithMaxResponseBytes was hit while the body was read.
type cappedBody struct {
	io.ReadCloser
	exceeded error
}

func (c *cappedBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		c.exceeded = err
	}
	return n, err
}

// tooLarge returns the cap error when the cap was hit while the body was read, whatever the decoder made of it. It is
// safe on a nil receiver (no cap set).
func (c *cappedBody) tooLarge() error {
	if c == nil {
		return nil
	}
	return c.exceeded
}

func handleResponseBody(r *http.Response, resultDef any, errDef error, maxBytes int64) (result any, err error, parseError error) {
	defer r.Body.Close()

	if r.StatusCode == http.StatusNoContent {
		return nil, nil, nil
	}

	// Process content encoding
	decodedBody, err := decode.Decode(r.Body, r.Header.Get("Content-Encoding"))
	if err != nil {
		return nil, nil, fmt.Errorf("cannot decode response body: %w", err)
	}

	// The JSON decoder reports a failed read as text, or not at all, so the cap is remembered here and reported as it is.
	var capped *cappedBody
	if maxBytes > 0 {
		capped = &cappedBody{ReadCloser: http.MaxBytesReader(nil, decodedBody, maxBytes)}
		decodedBody = capped
	}

	// Process content type, for example "application/json; charset=utf-8"
	contentType, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	contentType = strings.TrimSpace(contentType)
	if v, ok := resultDef.(*[]byte); ok {
		// Load response body as []byte
		bodyBytes, err := io.ReadAll(decodedBody)
		if err != nil {
			return nil, nil, fmt.Errorf(`cannot read resonse body: %w`, err)
		}
		*v = bodyBytes
		return v, nil, nil
	} else if v, ok := resultDef.(*string); ok {
		// Load response body as string
		bodyBytes, err := io.ReadAll(decodedBody)
		if err != nil {
			return nil, nil, fmt.Errorf(`cannot read resonse body: %w`, err)
		}
		*v = string(bodyBytes)
		return v, nil, nil
	} else if v, ok := resultDef.(io.WriteCloser); ok {
		// Stream response to io.WriteCloser
		if _, err := io.Copy(v, decodedBody); err != nil {
			return nil, nil, fmt.Errorf(`cannot read resonse body: %w`, err)
		}
		if err := v.Close(); err != nil {
			return nil, nil, fmt.Errorf(`cannot read resonse body: %w`, err)
		}
	} else if v, ok := resultDef.(io.Writer); ok {
		// Stream response to io.Writer
		if _, err := io.Copy(v, decodedBody); err != nil {
			return nil, nil, fmt.Errorf(`cannot read resonse body: %w`, err)
		}
	} else if isJSONContentType(contentType) {
		// Map JSON response
		if r.StatusCode > 199 && r.StatusCode < 300 && resultDef != nil {
			// Map JSON response to defined result
			decodeErr := json.NewDecoder(decodedBody).Decode(resultDef)
			if err := capped.tooLarge(); err != nil {
				return nil, nil, err
			}
			if decodeErr != nil {
				return nil, nil, fmt.Errorf(`cannot decode JSON result: %w`, decodeErr)
			}
			return resultDef, nil, nil
		} else if r.StatusCode > 399 && errDef != nil {
			// Map JSON response to defined error.
			// An empty body (typical of Storage API returning HTTP 409 Conflict under
			// workspace credentials lock contention) makes the decoder return io.EOF.
			// Treat that as "no error details available" and fall through so the typed
			// errDef is still populated via SetRequest/SetResponse and the caller can
			// branch on the HTTP status code (e.g. StatusCode()==409) instead of
			// receiving a generic "cannot decode JSON error: EOF" string that masks
			// the underlying status.
			decodeErr := json.NewDecoder(decodedBody).Decode(errDef)
			if err := capped.tooLarge(); err != nil {
				return nil, nil, err
			}
			if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
				return nil, nil, fmt.Errorf(`cannot decode JSON error: %w`, decodeErr)
			}
			// Set HTTP request
			var errWithReq errorWithRequest
			if errors.As(errDef, &errWithReq) {
				errWithReq.SetRequest(r.Request)
				errDef = errWithReq
			}
			// Set HTTP response
			var errWithRes errorWithResponse
			if errors.As(errDef, &errWithRes) {
				errWithRes.SetResponse(r)
				errDef = errWithRes
			}
			return nil, errDef, nil
		}
	}
	return nil, nil, nil
}

func handleSendError(startedAt time.Time, clientTimeout time.Duration, req *http.Request, err error) error {
	// Timeout
	var netErr net.Error
	if deadline, ok := req.Context().Deadline(); ok && errors.Is(err, context.DeadlineExceeded) {
		err = urlError(req, fmt.Errorf("timeout after (deadline) %s: %w", deadline.Sub(startedAt), err))
	} else if errors.Is(err, context.Canceled) {
		err = urlError(req, fmt.Errorf("canceled after %s", time.Since(startedAt)))
	} else if errors.As(err, &netErr) && netErr.Timeout() {
		if strings.Contains(err.Error(), "Client.Timeout exceeded") {
			err = urlError(req, fmt.Errorf("timeout after (client) %s: %w", clientTimeout, netErr))
		} else {
			err = urlError(req, fmt.Errorf("timeout after %s", time.Since(startedAt)))
		}
	}

	// Url error
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = fmt.Errorf(`request %s "%s" failed: %w`, strings.ToUpper(urlErr.Op), urlErr.URL, urlErr.Err)
	}

	return err
}

// roundTripper wraps a http.RoundTripper and adds trace and retry functionality.
type roundTripper struct {
	trace   *trace.ClientTrace
	retry   request.RetryConfig
	wrapped http.RoundTripper
}

func (rt roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	startedAt := time.Now()
	state := rt.retry.NewBackoff()
	attempt := 0
	for {
		// Trace request start
		if rt.trace != nil && rt.trace.HTTPRequestStart != nil {
			rt.trace.HTTPRequestStart(req)
		}

		// Wrap request body to get content length
		var counterReqBody *counter.ReadCloser
		if req.Body != nil && req.Body != http.NoBody {
			counterReqBody = counter.NewReadCloser(req.Body, nil)
			req.Body = counterReqBody
		}

		// Register low-level tracing
		if rt.trace != nil {
			req = req.WithContext(httptrace.WithClientTrace(ctx, &rt.trace.ClientTrace))
		}

		// Set retry attempt to the request context
		req = req.WithContext(context.WithValue(req.Context(), RetryAttemptContextKey, attempt))

		// Send
		res, err := rt.wrapped.RoundTrip(req)

		// Trace response
		if rt.trace != nil && rt.trace.HTTPResponse != nil {
			rt.trace.HTTPResponse(res, err)
		}

		// Track request done
		if rt.trace != nil && rt.trace.HTTPRequestDone != nil {
			var send int64
			if counterReqBody != nil {
				send = counterReqBody.Bytes()
			}
			if err != nil || res.Body == nil || res.Body == http.NoBody {
				// Error or empty body
				rt.trace.HTTPRequestDone(res, send, 0, err)
			} else {
				// Wrap response body to get content length
				res.Body = counter.NewReadCloser(
					res.Body,
					func(received int64, err error) {
						rt.trace.HTTPRequestDone(res, send, received, err)
					},
				)
			}
		}

		// Check if we should retry
		if rt.retry.Condition == nil || !rt.retry.Condition(res, err) || attempt >= rt.retry.Count {
			// No retry
			return res, err
		}

		// Close body before retry, it won't be used
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}

		// Get next delay
		delay := state.NextBackOff()
		if delay == backoff.Stop {
			// Stop
			return res, err
		}

		// Stop retrying if maximum elapsed time exceeded.
		if rt.retry.TotalRequestTimeout > 0 && time.Since(startedAt)+delay > rt.retry.TotalRequestTimeout {
			return res, err
		}

		// Trace retry
		attempt++
		if rt.trace != nil && rt.trace.RetryDelay != nil {
			rt.trace.RetryDelay(attempt, delay)
		}

		// Rewind body before retry
		if req.GetBody != nil {
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, fmt.Errorf("cannot rewind body: %w", err)
			}
		}

		// Wait
		select {
		case <-req.Context().Done():
			// context is canceled
			return nil, req.Context().Err()
		case <-time.After(delay):
			// time elapsed, retry
		}
	}
}

func ContextRetryAttempt(ctx context.Context) (int, bool) {
	v := ctx.Value(RetryAttemptContextKey)
	if v == nil {
		return 0, false
	}
	return v.(int), true
}

type errorWithRequest interface {
	error
	SetRequest(request *http.Request)
}

type errorWithResponse interface {
	error
	SetResponse(response *http.Response)
}

func urlError(req *http.Request, err error) *url.Error {
	return &url.Error{Op: req.Method, URL: req.URL.String(), Err: err}
}
