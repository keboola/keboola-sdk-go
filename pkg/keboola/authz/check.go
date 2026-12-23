package authz

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

// Check asks about one action.
type Check = management.AuthzCheck

// Branch names the branch of a check.
type Branch = management.AuthzBranch

// DefaultBranch is the default branch of the project.
func DefaultBranch() Branch {
	return management.AuthzDefaultBranch()
}

// BranchID is the branch with the given id.
func BranchID(id int) Branch {
	return management.AuthzBranchID(id)
}

// Actions which a service can ask about. The comment of each group names the
// fields an action takes besides its name.
const (
	// BranchID and ComponentID.
	ActionJobRun                = "queue:job:run"
	ActionJobCancel             = "queue:job:cancel"
	ActionSyncActionRun         = "sync-actions:action:run"
	ActionOAuthCredentialCreate = "oauth:credential:create"
	ActionOAuthCredentialDelete = "oauth:credential:delete"

	// BranchID.
	ActionVaultVariableList              = "vault:variable:list"
	ActionVaultVariableCreate            = "vault:variable:create"
	ActionVaultVariableUpdate            = "vault:variable:update"
	ActionVaultVariableDelete            = "vault:variable:delete"
	ActionNotificationSubscriptionCreate = "notification:subscription:create"
	ActionNotificationSubscriptionDelete = "notification:subscription:delete"
	ActionEditorSessionManage            = "editor:session:manage"

	// No other field.
	ActionJobList                 = "queue:job:list"
	ActionScheduleList            = "scheduler:schedule:list"
	ActionScheduleCreate          = "scheduler:schedule:create"
	ActionScheduleUpdate          = "scheduler:schedule:update"
	ActionScheduleDelete          = "scheduler:schedule:delete"
	ActionScheduleMigrate         = "scheduler:schedule:migrate"
	ActionSandboxAppList          = "sandboxes:app:list"
	ActionSandboxAppDetail        = "sandboxes:app:detail"
	ActionSandboxAppCreate        = "sandboxes:app:create"
	ActionSandboxAppUpdate        = "sandboxes:app:update"
	ActionSandboxAppDelete        = "sandboxes:app:delete"
	ActionSandboxAppDeploy        = "sandboxes:app:deploy"
	ActionSandboxCredentialManage = "sandboxes:app:credential:manage"
	ActionStreamSourceManage      = "stream:source:manage"
	ActionMetastoreObjectManage   = "metastore:object:manage"
	ActionBillingCreditTopUp      = "billing:credit:topUp"
)

// Subject is the user a question is about.
//
// Credential is the credential the service received with the request, of
// whatever kind: a session or personal access token, a Storage token, an OAuth
// access token or a user-context assertion. It is not a token which the service
// obtained in exchange for it. A raw Kubernetes token of a pod must never be
// put here: send the assertion obtained for the pod.
//
// The credential is left out of every textual form of a Subject.
type Subject struct {
	ProjectID  int
	Credential string
	// ClientIP is the address of the end user as the service sees it, behind its
	// trusted proxies. It is not the address of a calling service.
	ClientIP string
	// ReceivedAssertion marks a user-context assertion which another service
	// sent. ClientIP is then not sent, whatever it holds, as the service does not
	// see the user.
	ReceivedAssertion bool
}

// String implements fmt.Stringer.
func (s Subject) String() string {
	return fmt.Sprintf(
		"authz.Subject{ProjectID:%d, ClientIP:%q, ReceivedAssertion:%t}", s.ProjectID, s.ClientIP, s.ReceivedAssertion,
	)
}

// GoString implements fmt.GoStringer.
func (s Subject) GoString() string {
	return s.String()
}

// MarshalJSON implements json.Marshaler.
func (s Subject) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// LogValue implements slog.LogValuer.
func (s Subject) LogValue() slog.Value {
	return slog.StringValue(s.String())
}
