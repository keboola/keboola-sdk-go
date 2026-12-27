package authz_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/authz"
	"github.com/keboola/keboola-sdk-go/v2/pkg/keboola/management"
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
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// A service may put a RoundTripper of its own in the place of the default
// transport. Not parallel: it replaces a variable of net/http.
func TestNewClient_UsesADefaultTransportOfTheService(t *testing.T) { //nolint:paralleltest // replaces a variable of net/http
	server := newConnection(t, answerAll(true, "allow"))

	original := http.DefaultTransport
	var used atomic.Int32
	http.DefaultTransport = roundTripper(func(req *http.Request) (*http.Response, error) {
		used.Add(1)

		return original.RoundTrip(req)
	})
	defer func() { http.DefaultTransport = original }()

	client := newClient(t, testConfig(t, server.server.URL, &records{}))
	_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.NoError(t, err)
	assert.Equal(t, int32(1), used.Load())
}

// The context of a call ends with the call, also where the request lives on.
func TestAsk_TheContextOfACallEndsWithIt(t *testing.T) {
	t.Parallel()

	server := newConnection(t, answerAll(true, "allow"))
	var sent context.Context
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
		sent = req.Context()

		return http.DefaultTransport.RoundTrip(req)
	})}
	client := newClient(t, cfg)

	_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.NoError(t, err)
	require.ErrorIs(t, sent.Err(), context.Canceled)
}

// A request which ended between an answer worth a repeat and the repeat is not
// repeated: the answer stays the error.
func TestDecide_NoRepeatOnceTheRequestEnded(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	cfg := testConfig(t, "https://connection.example.com", &records{})
	cfg.HTTPClient = &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		cancel()

		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Body: http.NoBody, Request: req,
		}, nil
	})}
	client := newClient(t, cfg)

	_, err := client.Decide(ctx, question(enforced(), ruleMustNotRun(t)))
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Equal(t, http.StatusServiceUnavailable, checkErr.Status)
	assert.Equal(t, int32(1), calls.Load())
}

// The call of a comparison carries the values of the request, for example its trace.
func TestShadow_TheCallCarriesTheValuesOfTheRequest(t *testing.T) {
	t.Parallel()

	type key struct{}

	server := newConnection(t, answerAll(false, "allow"))
	sent := make(chan any, 1)
	cfg := testConfig(t, server.server.URL, &records{})
	cfg.HTTPClient = &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
		sent <- req.Context().Value(key{})

		return http.DefaultTransport.RoundTrip(req)
	})}
	client := newClient(t, cfg)

	ctx := context.WithValue(context.Background(), key{}, "of the request")
	_, err := client.Decide(ctx, question([]string{authz.FeatureShadow}, ruleSays(true)))
	require.NoError(t, err)
	assert.Equal(t, "of the request", <-sent)
	closeClient(t, client)
}

// Close closes the connections of a transport the Client made, never those of a
// transport the service gave.
func TestAsk_NamesTheClientAsTheOtherCallsDo(t *testing.T) {
	t.Parallel()

	var header http.Header
	server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
		header = r.Header.Clone()
		answerAll(true, "allow")(w, r, body, n)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.NoError(t, err)
	assert.Equal(t, management.NewConfiguration().UserAgent, header.Get("User-Agent"))
	assert.Equal(t, "application/json", header.Get("Content-Type"))
	assert.Equal(t, "application/json", header.Get("Accept"))
}

func TestClose_ClosesTheIdleConnectionsOfItsOwnTransport(t *testing.T) {
	t.Parallel()

	given := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(given.CloseIdleConnections)

	for name, tc := range map[string]struct {
		httpClient *http.Client
		closed     bool
	}{
		"own":   {nil, true},
		"given": {&http.Client{Transport: given}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			closed := make(chan struct{}, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				answerAll(true, "allow")(w, r, body, 0)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					closed <- struct{}{}
				}
			}
			server.Start()
			t.Cleanup(server.Close)

			cfg := testConfig(t, server.URL, &records{})
			cfg.HTTPClient = tc.httpClient
			client := newClient(t, cfg)
			_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
			require.NoError(t, err)
			closeClient(t, client)

			select {
			case <-closed:
				assert.True(t, tc.closed, "a connection of a given transport was closed")
			case <-time.After(time.Second):
				assert.False(t, tc.closed, "the idle connection stayed open")
			}
		})
	}
}

// No answer at all and an answer which cannot be read are told apart in the log.
func TestAsk_SaysThatThereWasNoAnswer(t *testing.T) {
	t.Parallel()

	server := newConnection(t, func(http.ResponseWriter, *http.Request, []byte, int) {
		panic(http.ErrAbortHandler)
	})
	client := newClient(t, testConfig(t, server.server.URL, &records{}))

	_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
	require.ErrorContains(t, err, "no answer")
	var checkErr *authz.Error
	require.ErrorAs(t, err, &checkErr)
	assert.Zero(t, checkErr.Status)
}

// A body which breaks off is a failure of the transport at every status: the call
// is repeated, and without an answer it is refused.
func TestDecide_ABodyWhichBreaksOffIsRepeatedAtEveryStatus(t *testing.T) {
	t.Parallel()

	for _, status := range []int{200, 400, 401, 403, 500, 503} {
		for name, recovers := range map[string]bool{"once": true, "twice": false} {
			t.Run(fmt.Sprintf("%d %s", status, name), func(t *testing.T) {
				t.Parallel()

				ok := answerAll(true, "allow")
				server := newConnection(t, func(w http.ResponseWriter, r *http.Request, body []byte, n int) {
					if n > 1 && recovers {
						ok(w, r, body, n)

						return
					}
					w.Header().Set("Content-Length", "1000")
					respond(w, status, `{"code":"authz.subjectInvalid"`)
				})
				client := newClient(t, testConfig(t, server.server.URL, &records{}))

				decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
				assert.Len(t, server.received(), 2)
				assert.Equal(t, recovers, decision.Allowed)
				if recovers {
					require.NoError(t, err)

					return
				}
				require.ErrorIs(t, err, authz.ErrUnavailable)
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				var checkErr *authz.Error
				require.ErrorAs(t, err, &checkErr)
				assert.Equal(t, status, checkErr.Status)
			})
		}
	}
}

// An answer which is too large would be as large again.
func TestDecide_ATooLargeRefusalIsNotRepeated(t *testing.T) {
	t.Parallel()

	for _, status := range []int{200, 400, 401} {
		server := newConnection(t, func(w http.ResponseWriter, _ *http.Request, _ []byte, _ int) {
			respond(w, status, strings.Repeat(" ", 1<<20+1))
		})
		client := newClient(t, testConfig(t, server.server.URL, &records{}))

		decision, err := decideOne(t, client, context.Background(), question(enforced(), ruleMustNotRun(t)))
		require.ErrorIs(t, err, authz.ErrUnavailable, status)
		assert.False(t, decision.Allowed, status)
		assert.Len(t, server.received(), 1, status)
	}
}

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
						_, err := client.Ask(context.Background(), subject(), []authz.Check{{Action: "queue:job:list"}})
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
