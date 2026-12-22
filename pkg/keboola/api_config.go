package keboola

import (
	"fmt"
	"time"

	otelMetric "go.opentelemetry.io/otel/metric"
	otelTrace "go.opentelemetry.io/otel/trace"

	"github.com/keboola/keboola-sdk-go/v2/pkg/client"
)

type apiConfig struct {
	client           *client.Client
	onSuccessTimeout time.Duration
	tracerProvider   otelTrace.TracerProvider
	meterProvider    otelMetric.MeterProvider
	// projectID is 0 when the token names its project itself.
	projectID int
}

type APIOption func(c *apiConfig)

func newAPIConfig(opts []APIOption) apiConfig {
	cfg := apiConfig{
		onSuccessTimeout: time.Minute,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	return cfg
}

func WithClient(cl *client.Client) APIOption {
	return func(c *apiConfig) {
		c.client = cl
	}
}

// WithProjectID names the project of every request, to Storage and to the other services of the stack. A bearer
// (a programmatic session or a personal access token, passed as "Bearer <token>") needs it; a Storage API token
// does not. The header is not carried along a redirect to another host.
func WithProjectID(projectID int) APIOption {
	if projectID <= 0 {
		panic(fmt.Errorf("project ID must be positive, got %d", projectID))
	}
	return func(c *apiConfig) {
		c.projectID = projectID
	}
}

func WithOnSuccessTimeout(timeout time.Duration) APIOption {
	return func(c *apiConfig) {
		c.onSuccessTimeout = timeout
	}
}

func WithTracerProvider(v otelTrace.TracerProvider) APIOption {
	return func(c *apiConfig) {
		c.tracerProvider = v
	}
}

func WithMeterProvider(v otelMetric.MeterProvider) APIOption {
	return func(c *apiConfig) {
		c.meterProvider = v
	}
}
