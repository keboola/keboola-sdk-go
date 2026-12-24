// Hand-written companion to the generated client — not produced by
// openapi-generator, keep when regenerating.
package management

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// AuthzAPIService handles Connection's internal authorization check.
//
// The endpoint requires internal Kubernetes ServiceAccount authentication
// with the internal:authz:check scope — build the client with
// NewAPIClientWithAuth and a KeboolaServiceAccountAuth.
//
// This is the transport only. Package pkg/keboola/authz decides what an answer,
// or the lack of one, means; services use that package.
type AuthzAPIService service

// AuthzAPI returns the hand-written authorization service for this client.
func (c *APIClient) AuthzAPI() *AuthzAPIService {
	return &AuthzAPIService{client: c}
}

// AuthzBranch names a branch either by its id or as the default one.
// The zero value names no branch and is left out of the request.
type AuthzBranch struct {
	id        int
	isDefault bool
	named     bool
}

// AuthzDefaultBranch is the default branch of the project.
func AuthzDefaultBranch() AuthzBranch {
	return AuthzBranch{isDefault: true, named: true}
}

// AuthzBranchID is the branch with the given id.
func AuthzBranchID(id int) AuthzBranch {
	return AuthzBranch{id: id, named: true}
}

// IsZero reports that no branch is named.
func (b AuthzBranch) IsZero() bool {
	return !b.named
}

// Valid reports that the value can be sent: no branch, the default one or a
// positive id. AuthzBranchID of another number names a branch which is none, and
// it is not dropped, so that the question never turns into one about the project.
func (b AuthzBranch) Valid() bool {
	return !b.named || b.isDefault || b.id > 0
}

// String implements fmt.Stringer: the branch id, "default", or "none" where no
// branch is named.
func (b AuthzBranch) String() string {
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
func (b AuthzBranch) MarshalJSON() ([]byte, error) {
	switch {
	case !b.named:
		return []byte("null"), nil
	case b.isDefault:
		return []byte(`"default"`), nil
	default:
		return []byte(strconv.Itoa(b.id)), nil
	}
}

// AuthzCheck asks about one action. Which of the other fields an action takes
// is fixed by the action.
type AuthzCheck struct {
	Action      string      `json:"action"`
	BranchID    AuthzBranch `json:"branchId,omitzero"`
	ComponentID string      `json:"componentId,omitempty"`
	// StoredBranch says that the service read BranchID from an object it keeps,
	// so that a branch which is gone is judged as a development one. Never set it
	// for an id which the caller chose, and never from input of a request.
	StoredBranch bool `json:"storedBranch,omitempty"`
}

// AuthzCheckRequest is the JSON body of the check.
type AuthzCheckRequest struct {
	ProjectID int `json:"projectId"`
	// ClientIP is the address of the end user, not of the calling service.
	ClientIP string       `json:"clientIp,omitempty"`
	Checks   []AuthzCheck `json:"checks"`
}

// AuthzCheckResult is the answer to one check.
type AuthzCheckResult struct {
	Action   string `json:"action"`
	Decision string `json:"decision"`
	DeniedBy string `json:"deniedBy,omitempty"`
}

// AuthzCheckResponse is the answer of the check. The fields are pointers where
// a missing value has to be told apart from a zero one.
type AuthzCheckResponse struct {
	CatalogRevision *int               `json:"catalogRevision"`
	Enforced        *bool              `json:"enforced"`
	Results         []AuthzCheckResult `json:"results"`
}

// maxAuthzAnswerBytes bounds the answer which is read. The longest one a stack
// gives by default, 100 results, is below 20 kB.
const maxAuthzAnswerBytes = 1 << 20

// ApiAuthzCheckRequest is the builder of a check call.
type ApiAuthzCheckRequest struct {
	ctx          context.Context
	ApiService   *AuthzAPIService
	subjectToken string
	body         *AuthzCheckRequest
}

// SubjectToken sets the credential of the user the question is about, whatever
// kind of credential it is. It is sent with the Bearer scheme.
func (r ApiAuthzCheckRequest) SubjectToken(subjectToken string) ApiAuthzCheckRequest {
	r.subjectToken = subjectToken
	return r
}

// AuthzCheckRequest sets the JSON body.
func (r ApiAuthzCheckRequest) AuthzCheckRequest(body AuthzCheckRequest) ApiAuthzCheckRequest {
	r.body = &body
	return r
}

// Execute sends the request.
func (r ApiAuthzCheckRequest) Execute() (*AuthzCheckResponse, *http.Response, error) {
	return r.ApiService.CheckExecute(r)
}

// Check asks whether a credential may do actions on objects of one project.
func (a *AuthzAPIService) Check(ctx context.Context) ApiAuthzCheckRequest {
	return ApiAuthzCheckRequest{ApiService: a, ctx: ctx}
}

// CheckExecute executes the request.
func (a *AuthzAPIService) CheckExecute(r ApiAuthzCheckRequest) (*AuthzCheckResponse, *http.Response, error) {
	if BearerValue(r.subjectToken) == "" {
		return nil, nil, &GenericOpenAPIError{error: "subjectToken is required"}
	}
	if r.body == nil {
		return nil, nil, &GenericOpenAPIError{error: "authzCheckRequest is required"}
	}

	basePath, err := a.client.cfg.ServerURLWithContext(r.ctx, "AuthzAPIService.Check")
	if err != nil {
		return nil, nil, &GenericOpenAPIError{error: err.Error()}
	}

	headerParams := map[string]string{
		"Content-Type":     "application/json",
		"Accept":           "application/json",
		HeaderSubjectToken: ensureBearerScheme(r.subjectToken),
	}

	req, err := a.client.prepareRequest(
		r.ctx, basePath+"/manage/internal/authz/check", http.MethodPost, r.body,
		headerParams, url.Values{}, url.Values{}, []formFile{},
	)
	if err != nil {
		return nil, nil, err
	}

	httpResponse, err := a.client.callAPI(req)
	if err != nil || httpResponse == nil {
		return nil, httpResponse, err
	}

	body, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxAuthzAnswerBytes+1))
	_ = httpResponse.Body.Close()
	httpResponse.Body = io.NopCloser(bytes.NewBuffer(body))
	if err != nil {
		return nil, httpResponse, err
	}
	if len(body) > maxAuthzAnswerBytes {
		return nil, httpResponse, &GenericOpenAPIError{error: "the answer is too large"}
	}

	if httpResponse.StatusCode >= 300 {
		return nil, httpResponse, &GenericOpenAPIError{body: body, error: httpResponse.Status}
	}

	var returnValue *AuthzCheckResponse
	if err := a.client.decode(&returnValue, body, httpResponse.Header.Get("Content-Type")); err != nil {
		return nil, httpResponse, &GenericOpenAPIError{body: body, error: err.Error()}
	}

	return returnValue, httpResponse, nil
}
