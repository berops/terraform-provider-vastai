package vastai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient returns a client for srv without the retrying HTTP client of
// New, which would spend seconds backing off before handing a 429 to the caller.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	gen, err := NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{ClientWithResponses: gen, create: gen}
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

// cutOff answers with a JSON body that ends before its announced length, as
// when the connection breaks in the middle of an answer.
func cutOff(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", "1000")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"instances":{"id":42,`))
}

// maintenancePage answers 200 with a page that did not come from the API.
func maintenancePage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<html><body>Down for maintenance</body></html>`))
}

// A wait whose polls keep failing ends when its time runs out, with the
// timeout that ended it as the error.
func TestWaitForIntendedStatusEndsAtTimeout(t *testing.T) {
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

// A 200 that did not come from the API is not taken for a missing instance,
// which would drop an instance from state that may still be rented.
func TestShowInstanceTellsForeignAnswerFromMissingInstance(t *testing.T) {
	t.Run("foreign answer", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) { maintenancePage(w) })
		_, err := client.ShowInstance(t.Context(), 42)
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("got error %v, want one that is not ErrNotFound", err)
		}
	})
	t.Run("missing instance", func(t *testing.T) {
		client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			respond(w, http.StatusOK, `{"instances":null}`)
		})
		if _, err := client.ShowInstance(t.Context(), 42); !errors.Is(err, ErrNotFound) {
			t.Errorf("got error %v, want ErrNotFound", err)
		}
	})
}

// The wait for a destroyed instance goes on through such an answer and only
// ends once the API itself says that the instance is gone.
func TestWaitForGoneIsNotFooledByForeignAnswer(t *testing.T) {
	shortenPollInterval(t)

	var polls atomic.Int32
	client := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) <= 2 {
			maintenancePage(w)
			return
		}
		respond(w, http.StatusOK, `{"instances":null}`)
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if _, err := client.WaitForIntendedStatus(ctx, 42, IntendedStatusGone, nil); err != nil {
		t.Fatalf("wait failed: %v", err)
	}
	if got := polls.Load(); got != 3 {
		t.Errorf("got %d polls, want 3", got)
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

// newRetryingClient returns a client built by New, with its real retry rules
// but without the seconds of backoff between attempts.
func newRetryingClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	old := retryWaitMin
	retryWaitMin = time.Millisecond
	t.Cleanup(func() { retryWaitMin = old })

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	client, err := New("key", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// In a test's list of statuses, noAnswer stands for a dropped connection and
// cutOffAnswer for an answer that breaks off half way.
const (
	noAnswer     = 0
	cutOffAnswer = -1
)

// answerInTurn answers each request with the next of statuses, and every
// request after those with the last one. It counts the requests it got.
func answerInTurn(t *testing.T, requests *atomic.Int32, okBody string, statuses ...int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		n := int(requests.Add(1))
		switch status := statuses[min(n, len(statuses))-1]; status {
		case noAnswer:
			dropConnection(t, w)
		case cutOffAnswer:
			cutOff(w)
		case http.StatusOK:
			respond(w, status, okBody)
		default:
			respond(w, status, `{"success":false,"msg":"failed"}`)
		}
	}
}

// A request that is safe to repeat is retried when it got no answer, was rate
// limited or failed on the server's side, maxRetries times in total. Only
// maxFailureRetries of those may be for something other than rate limiting.
func TestRetries(t *testing.T) {
	tests := []struct {
		name         string
		statuses     []int
		wantRequests int32
		wantErr      bool
	}{
		{"no answer then success", []int{noAnswer, noAnswer, 200}, 3, false},
		{"cut off answers then success", []int{cutOffAnswer, cutOffAnswer, 200}, 3, false},
		{"server error that stays", []int{503}, 1 + maxFailureRetries, true},
		{"rate limit that stays", []int{429}, 1 + maxRetries, true},
		{"rate limits do not use up the retries of other failures", []int{429, 504, 429, 500, 200}, 5, false},
		{"client error is not retried", []int{403}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests atomic.Int32
			client := newRetryingClient(t, answerInTurn(t, &requests, `{"instances":{"id":42,"actual_status":"running"}}`, tt.statuses...))

			_, err := client.ShowInstance(t.Context(), 42)
			if (err != nil) != tt.wantErr {
				t.Errorf("got error %v, want error: %t", err, tt.wantErr)
			}
			if got := requests.Load(); got != tt.wantRequests {
				t.Errorf("got %d requests, want %d", got, tt.wantRequests)
			}
		})
	}
}

// The requests that create something are only sent again when rate limited.
// No other failure proves that they were not carried out.
func TestCreatingRequestsAreOnlyRetriedWhenRateLimited(t *testing.T) {
	const rented = `{"success":true,"new_contract":42}`

	for _, status := range []int{noAnswer, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("rent answered %d", status), func(t *testing.T) {
			var requests atomic.Int32
			client := newRetryingClient(t, answerInTurn(t, &requests, rented, status, http.StatusOK))

			_, err := client.CreateInstance(t.Context(), 1, CreateInstanceJSONRequestBody{})
			if !errors.Is(err, ErrRentOutcomeUnknown) {
				t.Errorf("got error %v, want ErrRentOutcomeUnknown", err)
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("got %d requests, want 1", got)
			}
		})
		t.Run(fmt.Sprintf("ssh key answered %d", status), func(t *testing.T) {
			var requests atomic.Int32
			client := newRetryingClient(t, answerInTurn(t, &requests, `{"key":{"id":7}}`, status, http.StatusOK))

			if _, err := client.CreateSSHKey(t.Context(), "ssh-ed25519 AAAA test"); err == nil {
				t.Error("got no error, want the failure of the first request")
			}
			if got := requests.Load(); got != 1 {
				t.Errorf("got %d requests, want 1", got)
			}
		})
	}
	t.Run("rate limited rent is retried", func(t *testing.T) {
		var requests atomic.Int32
		client := newRetryingClient(t, answerInTurn(t, &requests, rented, http.StatusTooManyRequests, http.StatusOK))

		id, err := client.CreateInstance(t.Context(), 1, CreateInstanceJSONRequestBody{})
		if err != nil || id != 42 {
			t.Errorf("got instance %d and error %v, want 42 and no error", id, err)
		}
		if got := requests.Load(); got != 2 {
			t.Errorf("got %d requests, want 2", got)
		}
	})
}

// vast.ai answers a call that came too early with "Retry-After: 0". Taken
// literally, that would burn every retry at once: Retry-After can lengthen
// the wait before a retry but not shorten it.
func TestRetryBackoffIsNotShortenedByRetryAfter(t *testing.T) {
	const minWait, maxWait = time.Second, 30 * time.Second

	retryAfter := func(seconds string) *http.Response {
		return &http.Response{Header: http.Header{"Retry-After": {seconds}}}
	}
	if got := retryBackoff(minWait, maxWait, 0, retryAfter("0")); got < minWait {
		t.Errorf("got a wait of %s after Retry-After: 0, want at least %s", got, minWait)
	}
	if got := retryBackoff(minWait, maxWait, 0, retryAfter("10")); got != 10*time.Second {
		t.Errorf("got a wait of %s after Retry-After: 10, want 10s", got)
	}
}
