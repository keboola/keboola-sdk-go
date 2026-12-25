package authz

import (
	"encoding/json"
	"log/slog"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

// Actions of the Go services. Check.Action is a string, so any other action of
// Connection can be asked by its name. Which of the other fields of a Check an
// action takes is fixed by the action.
const (
	ActionStreamSourceManage    = "stream:source:manage"
	ActionMetastoreObjectManage = "metastore:object:manage"
)

// Credential holds the credential of a user. No textual form shows it, also not
// that of a struct which holds it in a private field: fmt calls no method there,
// but it does not follow the pointer either.
type Credential struct {
	value *string
}

// NewCredential wraps the credential a service received.
func NewCredential(value string) Credential {
	return Credential{value: &value}
}

func (c Credential) reveal() string {
	if c.value == nil {
		return ""
	}

	return *c.value
}

func (c Credential) isEmpty() bool {
	return management.BearerValue(c.reveal()) == ""
}

const redacted = "[redacted]"

// String implements fmt.Stringer.
func (c Credential) String() string {
	return redacted
}

// GoString implements fmt.GoStringer.
func (c Credential) GoString() string {
	return redacted
}

// MarshalJSON implements json.Marshaler.
func (c Credential) MarshalJSON() ([]byte, error) {
	return json.Marshal(redacted)
}

// LogValue implements slog.LogValuer.
func (c Credential) LogValue() slog.Value {
	return slog.StringValue(redacted)
}

// Subject is the user a question is about.
//
// Credential is the credential the service received with the request, of
// whatever kind: a session or personal access token, a Storage token, an OAuth
// access token or a user-context assertion. It is not a token which the service
// obtained in exchange for it. A raw Kubernetes token of a pod must never be
// put here: send the assertion obtained for the pod.
type Subject struct {
	ProjectID  int
	Credential Credential
	// ClientIP is the address of the end user as the service sees it, behind its
	// trusted proxies. It is not the address of a calling service.
	ClientIP string
	// ReceivedAssertion marks a user-context assertion which another service
	// sent. ClientIP is then not sent, whatever it holds, as the service does not
	// see the user.
	ReceivedAssertion bool
}
