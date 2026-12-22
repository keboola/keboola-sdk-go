package keboola_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/client"
	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola"
)

// projectHeaders records the X-KBC-ProjectId header of the requests a server gets, by path.
type projectHeaders struct {
	lock   sync.Mutex
	byPath map[string]string
}

func (h *projectHeaders) server(t *testing.T, handle http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.lock.Lock()
		h.byPath[r.URL.Path] = r.Header.Get("X-KBC-ProjectId")
		h.lock.Unlock()
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func answerJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

// The header goes to every service of the stack, which live on hosts of their own, and along a redirect within one
// host, never along a redirect to another host.
func TestWithProjectID_Wire(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	foreign := &projectHeaders{byPath: map[string]string{}}
	foreignServer := foreign.server(t, func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, `[]`) })

	services := &projectHeaders{byPath: map[string]string{}}
	queue := services.server(t, func(w http.ResponseWriter, _ *http.Request) { answerJSON(w, `[]`) })
	scheduler := services.server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/schedules" {
			http.Redirect(w, r, foreignServer.URL+"/elsewhere", http.StatusFound)
			return
		}
		answerJSON(w, `[]`)
	})
	storage := services.server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/storage/":
			answerJSON(w, `{"services":[{"id":"queue","url":"`+queue.URL+`"},{"id":"scheduler","url":"`+scheduler.URL+`"}],"features":[]}`)
		case "/v2/storage/dev-branches":
			http.Redirect(w, r, "/v2/storage/moved", http.StatusFound)
		case "/v2/storage/tokens/verify":
			answerJSON(w, `{"id":"1"}`)
		default:
			answerJSON(w, `[]`)
		}
	})

	c := client.New()
	api, err := keboola.NewAuthorizedAPI(ctx, storage.URL, "Bearer test", keboola.WithClient(&c), keboola.WithProjectID(123))
	require.NoError(t, err)

	_, err = api.VerifyTokenRequest("Bearer test").Send(ctx)
	require.NoError(t, err)
	_, err = api.ListBranchesRequest().Send(ctx)
	require.NoError(t, err)
	_, err = api.SearchJobsRequest().Send(ctx)
	require.NoError(t, err)
	_, err = api.ListSchedulesRequest().Send(ctx)
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"/v2/storage/":              "123",
		"/v2/storage/tokens/verify": "123",
		"/v2/storage/dev-branches":  "123",
		"/v2/storage/moved":         "123",
		"/search/jobs":              "123",
		"/schedules":                "123",
	}, services.byPath)
	assert.Equal(t, map[string]string{"/elsewhere": ""}, foreign.byPath)
}
