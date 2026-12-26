package keboola

import (
	"strings"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
)

// Prefixes of Connection programmatic bearer tokens. Unlike legacy Storage
// tokens, these are sent in the "Authorization: Bearer <token>" header and
// must be exchanged for a legacy Storage token before calling Storage-token
// based APIs — see StorageTokenExchanger.
const (
	// TokenPrefixAccessToken marks a short-lived session access token
	// issued by Connection's programmatic login.
	TokenPrefixAccessToken = "kbc_at_"
	// TokenPrefixPersonalAccessToken marks a long-lived personal access token.
	TokenPrefixPersonalAccessToken = "kbc_pat_" //nolint:gosec // token prefix, not a credential
)

// IsProgrammaticToken reports whether the token is a Connection programmatic
// bearer token (kbc_at_* or kbc_pat_*). The "Bearer" scheme is read as by
// management.BearerValue, so both raw tokens and Authorization header values
// match.
func IsProgrammaticToken(token string) bool {
	token = management.BearerValue(token)

	return strings.HasPrefix(token, TokenPrefixAccessToken) ||
		strings.HasPrefix(token, TokenPrefixPersonalAccessToken)
}
