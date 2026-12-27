package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

const checkPath = "/manage/internal/authz/check"

// maxAnswerBytes bounds the answer which is read. The longest one a stack gives
// by default, 100 results, is below 20 kB.
const maxAnswerBytes = 1 << 20

// userAgent is the one of the other calls of package management.
var userAgent = management.NewConfiguration().UserAgent

// Branch names a branch either by its id or as the default one.
// The zero value names no branch and is left out of the request.
type Branch struct {
	id        int
	isDefault bool
	named     bool
}

// DefaultBranch is the default branch of the project.
func DefaultBranch() Branch {
	return Branch{isDefault: true, named: true}
}

// BranchID is the branch with the given id.
func BranchID(id int) Branch {
	return Branch{id: id, named: true}
}

// IsZero reports that no branch is named.
func (b Branch) IsZero() bool {
	return !b.named
}

// Valid reports that the value can be sent: no branch, the default one or a
// positive id. BranchID of another number names a branch which is none, and
// it is not dropped, so that the question never turns into one about the project.
func (b Branch) Valid() bool {
	return !b.named || b.isDefault || b.id > 0
}

// String implements fmt.Stringer: the branch id, "default", or "none" where no
// branch is named.
func (b Branch) String() string {
	switch {
	case !b.named:
		return "none"
	case b.isDefault:
		return "default"
	default:
		return strconv.Itoa(b.id)
	}
}

// MarshalJSON writes the branch id as a number, the default branch as "default"
// and no branch as null.
func (b Branch) MarshalJSON() ([]byte, error) {
	switch {
	case !b.named:
		return []byte("null"), nil
	case b.isDefault:
		return []byte(`"default"`), nil
	default:
		return []byte(strconv.Itoa(b.id)), nil
	}
}

// Check asks about one action. Which of the other fields an action takes
// is fixed by the action.
type Check struct {
	Action      string `json:"action"`
	BranchID    Branch `json:"branchId,omitzero"`
	ComponentID string `json:"componentId,omitempty"`
	// StoredBranch says that the service read BranchID from an object it keeps,
	// so that a branch which is gone is judged as a development one. Never set it
	// for an id which the caller chose, and never from input of a request.
	StoredBranch bool `json:"storedBranch,omitempty"`
}

type checkRequest struct {
	ProjectID int     `json:"projectId"`
	ClientIP  string  `json:"clientIp,omitempty"`
	Checks    []Check `json:"checks"`
}

// checkResponse is the answer. Enforced is a pointer, as a missing value is not
// the same as false.
type checkResponse struct {
	Enforced *bool `json:"enforced"`
	Results  []struct {
		Action   string `json:"action"`
		Decision string `json:"decision"`
		DeniedBy string `json:"deniedBy"`
	} `json:"results"`
}

// post sends one question. The status is 0 where there was no answer. An *Error
// is a failure of this process, any other error one of the transport. The secrets
// are the ones the question was sent with.
func (c *Client) post(
	ctx context.Context, credential Credential, question checkRequest,
) (status int, answer []byte, secrets []string, err error) {
	identity, err := c.identity.AuthHeaders()
	if err != nil {
		return 0, nil, nil, &Error{kind: ErrUnavailable, reason: "the identity of the service cannot be read", cause: err}
	}
	payload, err := json.Marshal(question)
	if err != nil {
		return 0, nil, nil, unavailable("the question cannot be written")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.address, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, nil, unavailable("the question cannot be sent")
	}
	subject := management.BearerValue(credential.reveal())
	secrets = []string{subject}
	for name, value := range identity {
		request.Header.Set(name, value)
		secrets = append(secrets, management.BearerValue(value))
	}
	request.Header.Set("User-Agent", userAgent)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set(management.HeaderSubjectToken, "Bearer "+subject)

	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, nil, secrets, err
	}
	defer func() { _ = response.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxAnswerBytes+1))
	if err == nil && len(body) > maxAnswerBytes {
		return response.StatusCode, nil, secrets, errTooLarge
	}

	return response.StatusCode, body, secrets, err
}

var errTooLarge = errors.New("the answer is too large")
