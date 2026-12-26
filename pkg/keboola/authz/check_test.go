package authz_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestSubject_HidesTheCredential(t *testing.T) {
	t.Parallel()

	value := subject()
	q := question(nil, nil)
	q.Subject = value
	// A service keeps a Subject or a Question in its own struct, where fmt calls
	// no method of theirs.
	private := struct {
		s authz.Subject
		p *authz.Subject
		q authz.Question
		c authz.Credential
	}{value, &value, q, value.Credential}

	encoded, err := json.Marshal(struct{ S authz.Subject }{value})
	require.NoError(t, err)

	texts := []string{string(encoded), value.Credential.LogValue().String()}
	texts = append(texts, slogText(value), slogText(&value), slogText(q), slogText(private), slogText(&private))
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%t"} {
		for _, item := range []any{value, &value, q, &q, value.Credential, private, &private} {
			texts = append(texts, fmt.Sprintf(verb, item))
		}
	}

	for _, text := range texts {
		assert.NotContains(t, text, userCredential)
		assert.NotContains(t, strings.ToLower(text), hex.EncodeToString([]byte(userCredential)))
	}
}

func TestCredential_ShowsThatItIsRedacted(t *testing.T) {
	t.Parallel()

	credential := authz.NewCredential(userCredential)
	encoded, err := json.Marshal(credential)
	require.NoError(t, err)

	assert.JSONEq(t, `"[redacted]"`, string(encoded))
	assert.Equal(t, "[redacted]", credential.String())
	assert.Equal(t, "[redacted]", credential.GoString())
	assert.Equal(t, "[redacted]", credential.LogValue().String())
}

func TestCredential_InJSONAndBehindTheScheme(t *testing.T) {
	t.Parallel()

	encoded, err := json.Marshal(authz.NewCredential(userCredential))
	require.NoError(t, err)
	assert.JSONEq(t, `"[redacted]"`, string(encoded))

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusOK, `{"enforced":true,"results":[
			{"action":"stream:source:manage","decision":"deny","deniedBy":"`+userCredential+`"}]}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	q := question(enforced(), ruleMustNotRun(t))
	q.Subject.Credential = authz.NewCredential("bearer " + userCredential)
	decision, err := decideOne(t, client, context.Background(), q)
	require.NoError(t, err)
	assert.Empty(t, decision.DeniedBy)
}

func TestDecide_ASchemeAloneIsNoCredential(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	for _, credential := range []string{"Bearer", "Bearer   ", "bearer\t", " BEARER \n "} {
		q := question(enforced(), ruleMustNotRun(t))
		q.Subject.Credential = authz.NewCredential(credential)
		_, err := client.Decide(context.Background(), q)
		require.ErrorIs(t, err, authz.ErrUnavailable, "%q", credential)
		assert.ErrorContains(t, err, "there is no credential to ask about", "%q", credential)
	}
	assert.Empty(t, server.received())

	q := question(enforced(), ruleMustNotRun(t))
	q.Subject.Credential = authz.NewCredential("bearer\t" + userCredential)
	_, err := client.Decide(context.Background(), q)
	require.NoError(t, err)
	assert.Equal(t, "Bearer "+userCredential, server.received()[0].Subject)
}

func TestDecide_ACredentialBehindATabIsNotKept(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
		respond(w, http.StatusForbidden, `{"code":"`+userCredential+`"}`)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	q := question(enforced(), ruleMustNotRun(t))
	q.Subject.Credential = authz.NewCredential("Bearer\t" + userCredential)
	_, err := client.Decide(context.Background(), q)
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Empty(t, checkErr.Code)
}

// The names are what Connection knows the actions and reasons by.
func TestNames_AreThoseOfConnection(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "stream:source:manage", authz.ActionStreamSourceManage)
	assert.Equal(t, "metastore:object:manage", authz.ActionMetastoreObjectManage)
	assert.Equal(t, "userRole", authz.DeniedByUserRole)
	assert.Equal(t, "grants", authz.DeniedByGrants)
}
