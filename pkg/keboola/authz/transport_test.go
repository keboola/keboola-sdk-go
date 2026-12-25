package authz_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
)

func TestDecide_FollowsNoRedirect(t *testing.T) {
	t.Parallel()

	target := newConnection(t, answerAll(true, "allow"))
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, _ []byte, _ int) {
		http.Redirect(w, r, target.server.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{}
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.ErrorIs(t, err, authz.ErrUnavailable)
	assert.Empty(t, target.received())
	assert.Nil(t, cfg.HTTPClient.CheckRedirect, "the client of the caller stays untouched")
	assert.Nil(t, cfg.HTTPClient.Transport, "the client of the caller stays untouched")
}

// A second burst of calls runs on the connections of the first one. The default
// transport would keep two of them.
func TestNewClient_KeepsIdleConnectionsOfTheDefaultTransport(t *testing.T) {
	t.Parallel()

	const atOnce = 8

	for name, httpClient := range map[string]*http.Client{"no client": nil, "no transport": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Every call of a burst waits for the others, so each needs a
			// connection of its own.
			var lock sync.Mutex
			waiting, all := 0, make(chan struct{})
			arrive := func() <-chan struct{} {
				lock.Lock()
				defer lock.Unlock()

				burst := all
				if waiting++; waiting == atOnce {
					waiting, all = 0, make(chan struct{})
					close(burst)
				}

				return burst
			}

			var opened atomic.Int32
			ok := answerAll(true, "allow")
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				<-arrive()
				ok(w, r, body, 0)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					opened.Add(1)
				}
			}
			server.Start()
			t.Cleanup(server.Close)

			cfg := testConfig(t, server.URL, &records{})
			cfg.HTTPClient = httpClient
			client := newClient(t, cfg)

			for range 2 {
				var burst sync.WaitGroup
				for range atOnce {
					burst.Go(func() {
						_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: authz.ActionJobList}})
						assert.NoError(t, err)
					})
				}
				burst.Wait()
			}

			assert.Equal(t, int32(atOnce), opened.Load())
		})
	}
}

func TestNewClient_KeepsNoCookies(t *testing.T) {
	t.Parallel()

	var cookies atomic.Int32
	ok := answerAll(true, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		cookies.Add(int32(len(r.Cookies())))
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "of-one-user"})
		ok(w, r, body, n)
	})
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Jar: jar}
	client := newClient(t, cfg)

	for range 2 {
		_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
		require.NoError(t, err)
	}
	assert.Zero(t, cookies.Load())
	assert.NotNil(t, cfg.HTTPClient.Jar, "the client of the caller stays untouched")
}

func TestNewClient_TheTimeoutOfAGivenClientDoesNotApply(t *testing.T) {
	t.Parallel()

	ok := answerAll(true, "allow")
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		time.Sleep(100 * time.Millisecond)
		ok(w, r, body, n)
	})
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Timeout: 10 * time.Millisecond}
	client := newClient(t, cfg)

	_, err := client.Decide(context.Background(), question(enforced(), ruleMustNotRun(t)))
	require.NoError(t, err)
	assert.Equal(t, 10*time.Millisecond, cfg.HTTPClient.Timeout, "the client of the caller stays untouched")
}
