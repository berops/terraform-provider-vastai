package vastai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient returns a client for srv without the retrying HTTP client of
// New, which would spend 15s backing off before handing a 429 to the caller.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	gen, err := NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{ClientWithResponses: gen, rent: gen}
}

func shortenPollInterval(t *testing.T) {
	t.Helper()
	old := pollInterval
	pollInterval = 5 * time.Millisecond
	t.Cleanup(func() { pollInterval = old })
}

func respond(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// dropConnection closes the connection without answering, as a network error.
func dropConnection(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Error("response writer cannot be hijacked")
		return
	}
	conn, _, err := hijacker.Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

// A wait that runs out of time while every poll is rate limited says so,
// rather than only reporting that no status was seen.
func TestWaitForIntendedStatusReportsRateLimitedPolls(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusTooManyRequests, `{"detail":"API requests too frequent"}`)
	})

	timeout := errors.New("delete timeout of 10m reached")
	ctx, cancel := context.WithTimeoutCause(t.Context(), 50*time.Millisecond, timeout)
	defer cancel()

	_, err := client.WaitForIntendedStatus(ctx, 42, IntendedStatusGone, nil)
	if !errors.Is(err, timeout) {
		t.Fatalf("got error %v, want it to wrap the timeout cause", err)
	}
	for _, want := range []string{"last actual status none seen", "last poll failed", "API requests too frequent", "status 429"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// Polls that fail on the API's side or get no answer are repeated, the wait
// still succeeds once the instance is ready.
func TestWaitForIntendedStatusSurvivesTransientPollErrors(t *testing.T) {
	shortenPollInterval(t)

	var polls atomic.Int32
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		switch polls.Add(1) {
		case 1:
			respond(w, http.StatusBadGateway, `<html>502 Bad Gateway</html>`)
		case 2:
			dropConnection(t, w)
		case 3:
			respond(w, http.StatusOK, `{"instances":{"id":42,"actual_status":"loading"}}`)
		default:
			respond(w, http.StatusOK, `{"instances":{"id":42,"actual_status":"running"}}`)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	inst, err := client.WaitForIntendedStatus(ctx, 42, IntendedStatusRunning, nil)
	if err != nil {
		t.Fatalf("wait failed: %v", err)
	}
	if got := inst.ActualStatus.GetOrEmpty(); got != ActualStatusRunning {
		t.Errorf("got actual status %q, want %q", got, ActualStatusRunning)
	}
	if got := polls.Load(); got != 4 {
		t.Errorf("got %d polls, want 4", got)
	}
}

// An error that will not go away by itself still ends the wait at once.
func TestWaitForIntendedStatusStopsOnDefinitiveError(t *testing.T) {
	shortenPollInterval(t)

	var polls atomic.Int32
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		respond(w, http.StatusUnauthorized, `{"success":false,"msg":"invalid API key"}`)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	_, err := client.WaitForIntendedStatus(ctx, 42, IntendedStatusRunning, nil)
	if err == nil || !strings.Contains(err.Error(), "invalid API key") {
		t.Fatalf("got error %v, want the API's own error", err)
	}
	if got := polls.Load(); got != 1 {
		t.Errorf("got %d polls, want 1", got)
	}
}

// Cancelling the apply does not abandon a rent request that is in flight: the
// instance it rents has to be recorded.
func TestCreateInstanceIgnoresCancellation(t *testing.T) {
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		respond(w, http.StatusOK, `{"success":true,"new_contract":42}`)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()

	id, err := client.CreateInstance(ctx, 1, CreateInstanceJSONRequestBody{})
	if err != nil {
		t.Fatalf("rent failed: %v", err)
	}
	if id != 42 {
		t.Errorf("got instance ID %d, want 42", id)
	}
}

// A rent request that got no answer may have gone through, and says so. An
// answer from the API, a refusal included, is definitive.
func TestCreateInstanceUnknownOutcome(t *testing.T) {
	t.Run("no answer", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { dropConnection(t, w) })
		_, err := client.CreateInstance(t.Context(), 1, CreateInstanceJSONRequestBody{})
		if !errors.Is(err, ErrRentOutcomeUnknown) {
			t.Errorf("got error %v, want ErrRentOutcomeUnknown", err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			respond(w, http.StatusBadRequest, `{"success":false,"msg":"insufficient credit"}`)
		})
		_, err := client.CreateInstance(t.Context(), 1, CreateInstanceJSONRequestBody{})
		if err == nil || errors.Is(err, ErrRentOutcomeUnknown) || errors.Is(err, ErrOfferUnavailable) {
			t.Errorf("got error %v, want a plain API error", err)
		}
	})
	t.Run("offer taken", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			respond(w, http.StatusNotFound, `{"success":false,"error":"no_such_ask"}`)
		})
		_, err := client.CreateInstance(t.Context(), 1, CreateInstanceJSONRequestBody{})
		if !errors.Is(err, ErrOfferUnavailable) {
			t.Errorf("got error %v, want ErrOfferUnavailable", err)
		}
	})
}

// The rent request gets a longer timeout than the other requests.
func TestNewGivesRentRequestItsOwnClient(t *testing.T) {
	client, err := New("key", "http://127.0.0.1:1")
	if err != nil {
		t.Fatal(err)
	}
	if client.rent == nil || client.rent == client.ClientWithResponses {
		t.Error("the rent request shares the client of ordinary requests")
	}
	if rentTimeout <= requestTimeout {
		t.Errorf("rent timeout %s is not longer than the request timeout %s", rentTimeout, requestTimeout)
	}
}
