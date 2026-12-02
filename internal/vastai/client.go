package vastai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/go-retryablehttp"
)

const (
	IntendedStatusRunning = "running"
	IntendedStatusStopped = "stopped"
	IntendedStatusGone    = "gone"
)

const (
	ActualStatusRunning = "running"
	ActualStatusExited  = "exited"
	ActualStatusUnknown = "unknown"
	ActualStatusOffline = "offline"
)

var actualStatusFor = map[string]string{
	IntendedStatusRunning: ActualStatusRunning,
	IntendedStatusStopped: ActualStatusExited,
}

// pollInterval is a variable only so that tests can shorten it.
var pollInterval = 10 * time.Second

// retryWaitMin is the wait before the first retry of a request, doubled for
// each further one. A variable only so that tests can shorten it.
var retryWaitMin = time.Second

const (
	// requestTimeout bounds one attempt of an ordinary request.
	requestTimeout = 60 * time.Second
	// createTimeout bounds one attempt of a request that creates something,
	// see Client.create.
	createTimeout = 5 * time.Minute

	// maxRetries caps the retries of one request, whatever made each of them
	// necessary. It is sized for rate limiting: vast.ai turns down a call that
	// follows too closely on another to the same endpoint, which the resources
	// that Terraform handles in parallel run into easily. Such an answer comes
	// at once and a short wait cures it, so these retries are cheap.
	maxRetries = 4
	// maxFailureRetries caps how many of those retries may follow a failure
	// other than rate limiting, a server error or no answer. A failure that
	// outlasts them usually lasts a while and each attempt may take its full
	// timeout, so more retries would only delay the error.
	maxFailureRetries = 2
)

var (
	ErrNotFound = errors.New("not found")
	// ErrOfferUnavailable is returned by CreateInstance when the offer was
	// rented by someone else or withdrawn between the search and the rent.
	ErrOfferUnavailable = errors.New("offer no longer available")
	// ErrRentOutcomeUnknown is returned by CreateInstance when the rent
	// request got no usable answer, so the offer may or may not be rented.
	ErrRentOutcomeUnknown = errors.New("the outcome of the rent request is unknown: " +
		"the offer may have been rented, check the Vast.ai console for an instance that Terraform does not track")
	// errNotJSON is returned for a successful answer that is not JSON. The API
	// always answers in JSON, so such an answer comes from something in front
	// of it, a proxy's maintenance page for one, and says nothing about what
	// was asked for.
	errNotJSON = errors.New("the answer is not the JSON the API sends")
)

type Client struct {
	// The embedded client sends every request that is safe to repeat: reads,
	// and writes that lead to the same result when sent twice.
	*ClientWithResponses
	// create sends the two requests that create something, renting an offer
	// and registering an SSH key. A server error or a missing answer does not
	// prove that such a request was not carried out, so they are only retried
	// when rate limited: sent again otherwise, the rent would find its offer
	// taken and move on to rent another. They also get createTimeout instead
	// of requestTimeout, so that a slow answer carrying the new ID is not
	// given up on.
	create *ClientWithResponses
	bearer string
}

func New(apiKey, baseURL string) (*Client, error) {
	bearer := "Bearer " + apiKey
	auth := func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", bearer)
		req.Header.Set("Accept", "application/json")
		return nil
	}
	c, err := newAPIClient(baseURL, requestTimeout, true, auth)
	if err != nil {
		return nil, err
	}
	create, err := newAPIClient(baseURL, createTimeout, false, auth)
	if err != nil {
		return nil, err
	}
	return &Client{ClientWithResponses: c, create: create, bearer: bearer}, nil
}

// newAPIClient builds the generated client on top of an HTTP client that
// gives each attempt the given timeout and retries a failed request up to
// maxRetries times, backing off in between.
//
// What is retried is the library's default policy, the usual one of HTTP
// clients: a request that got no answer (a network error or a timeout), 429
// Too Many Requests, and every 5xx but 501. Those may clear by themselves,
// any other answer will be the same when asked again. Only maxFailureRetries
// of the retries may be for something other than a 429, see retryRepeatable.
//
// That policy repeats a request without knowing whether the first one was
// carried out, so it only suits a request that is safe to repeat. With
// repeatable false only a 429 is retried, the one failure that says the
// request was not processed.
func newAPIClient(baseURL string, timeout time.Duration, repeatable bool, auth RequestEditorFn) (*ClientWithResponses, error) {
	rc := retryablehttp.NewClient()
	rc.Logger = nil
	rc.RetryMax = maxRetries
	rc.RetryWaitMin = retryWaitMin
	rc.RetryWaitMax = 30 * time.Second
	rc.HTTPClient.Timeout = timeout // per attempt
	rc.HTTPClient.Transport = wholeAnswer{rc.HTTPClient.Transport}
	rc.CheckRetry = retryRepeatable
	if !repeatable {
		rc.CheckRetry = retryRateLimited
	}
	rc.Backoff = retryBackoff
	// Hand the last answer back to the caller instead of swallowing it, so
	// check() can surface the API's own message, e.g. "requests too frequent".
	rc.ErrorHandler = retryablehttp.PassthroughErrorHandler
	httpClient := rc.StandardClient()
	httpClient.Transport = countFailures{httpClient.Transport}
	return NewClientWithResponses(baseURL,
		WithHTTPClient(httpClient),
		WithRequestEditorFn(auth),
	)
}

// failuresKey is the context key of a request's count of attempts that failed
// for something other than rate limiting.
type failuresKey struct{}

// countFailures gives every request that count, for retryRepeatable to keep.
// It sits outside the retries, which all see the context of the one request.
type countFailures struct{ next http.RoundTripper }

func (t countFailures) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := context.WithValue(req.Context(), failuresKey{}, new(int))
	return t.next.RoundTrip(req.WithContext(ctx))
}

// retryRepeatable is the retry policy of requests that are safe to repeat, see
// newAPIClient. It is the library's default one, except that it stops
// retrying a request once more than maxFailureRetries of its attempts have
// failed for something other than rate limiting.
func retryRepeatable(ctx context.Context, resp *http.Response, err error) (bool, error) {
	retry, checkErr := retryablehttp.DefaultRetryPolicy(ctx, resp, err)
	rateLimited := err == nil && resp.StatusCode == http.StatusTooManyRequests
	failures, counted := ctx.Value(failuresKey{}).(*int)
	if !retry || rateLimited || !counted {
		return retry, checkErr
	}
	*failures++
	return *failures <= maxFailureRetries, checkErr
}

// wholeAnswer reads the body of every answer before handing the answer on. A
// connection that breaks off in the middle of a body then fails the request
// the same way as one that got no answer at all: it is retried by the same
// rules and reaches the caller as the same kind of error. Read later, by the
// generated client, such a failure would be neither.
type wholeAnswer struct{ next http.RoundTripper }

func (t wholeAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading the answer (status %d): %w", resp.StatusCode, err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// retryRateLimited is the retry policy of requests that are not safe to
// repeat, see newAPIClient.
func retryRateLimited(_ context.Context, resp *http.Response, err error) (bool, error) {
	return err == nil && resp.StatusCode == http.StatusTooManyRequests, nil
}

// retryBackoff spaces out retries. The wait doubles with every attempt and
// gets up to half as much again at random (1-1.5s, 2-3s, 4-6s, then 8-12s),
// which keeps the requests of resources that Terraform handles in parallel
// from retrying in step.
//
// vast.ai enforces a minimum interval between calls to the same endpoint and
// answers a too-early call with a 429 and "Retry-After: 0", which the
// library's default backoff takes literally, burning every retry within the
// same sub-second window. We always wait at least minWait*2^attempt and only
// let Retry-After lengthen that wait, never shorten it.
func retryBackoff(minWait, maxWait time.Duration, attemptNum int, resp *http.Response) time.Duration {
	wait := minWait * time.Duration(1<<uint(attemptNum))
	wait += rand.N(wait/2 + 1)
	if resp != nil {
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			wait = max(wait, time.Duration(secs)*time.Second)
		}
	}
	return min(wait, maxWait)
}

type APIError struct {
	StatusCode int
	Code       string // the "error" field, e.g. "no_ssh_key"; may be empty
	Message    string
}

func (e *APIError) Error() string {
	if e.Code != "" && e.Code != e.Message {
		return fmt.Sprintf("vast.ai: %s: %s (status %d)", e.Code, e.Message, e.StatusCode)
	}
	return fmt.Sprintf("vast.ai: %s (status %d)", e.Message, e.StatusCode)
}

func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.StatusCode == http.StatusNotFound
}

type response interface {
	StatusCode() int
	GetBody() []byte
}

func check(r response, err error) error {
	if err != nil {
		return err
	}
	var env struct {
		Success *bool  `json:"success"`
		Error   string `json:"error"`
		Msg     string `json:"msg"`
		Detail  string `json:"detail"` // used by 429 responses
	}
	body := r.GetBody()
	_ = json.Unmarshal(body, &env) // best effort; error bodies are not always JSON
	// A 3xx only reaches us when the redirect could not be followed; treat it
	// as a failure rather than letting the call look successful.
	if r.StatusCode() < 300 && (env.Success == nil || *env.Success) {
		return nil
	}
	return &APIError{
		StatusCode: r.StatusCode(),
		Code:       env.Error,
		Message:    cmp.Or(env.Msg, env.Detail, env.Error, strings.TrimSpace(string(body)), http.StatusText(r.StatusCode())),
	}
}

// excerpt returns the start of an unexpected body, enough to recognise it in
// an error message.
func excerpt(body []byte) string {
	const limit = 200
	if len(body) > limit {
		return strings.TrimSpace(string(body[:limit])) + "..."
	}
	return strings.TrimSpace(string(body))
}

func hasCode(err error, code string) bool {
	var e *APIError
	return errors.As(err, &e) && e.Code == code
}

func hasStatus(err error, status int) bool {
	var e *APIError
	return errors.As(err, &e) && e.StatusCode == status
}

// Vast.ai uses three different IDs that are easy to mix up:
//
//   - offer ID (the API also says "ask"): a rentable slot on the marketplace.
//     It is consumed by renting it and never appears on the instance again.
//   - instance ID (the API also says "contract"): the rented instance. This is
//     what every instance endpoint takes and what the resource stores as `id`.
//   - machine ID: the physical host an offer or instance lives on.
//
// Offer is the subset of a marketplace offer the provider uses.
type Offer struct {
	OfferID     int64   `json:"id"`
	MachineID   int64   `json:"machine_id"`
	GPUName     string  `json:"gpu_name"`
	NumGPUs     int64   `json:"num_gpus"`
	DPHTotal    float64 `json:"dph_total"`
	Geolocation string  `json:"geolocation"`
}

// SearchOffers queries the marketplace. The query uses the API's own filter
// syntax, e.g. {"gpu_name": {"eq": "RTX 4090"}, "limit": 5}, see
// https://docs.vast.ai/api-reference/search/search-offers.
func (c *Client) SearchOffers(ctx context.Context, query map[string]any) ([]Offer, error) {
	body, err := json.Marshal(query)
	if err != nil {
		return nil, fmt.Errorf("searching offers: encoding query: %w", err)
	}
	r, err := c.SearchOffersWithBodyWithResponse(ctx, "application/json", bytes.NewReader(body))
	if err := check(r, err); err != nil {
		return nil, fmt.Errorf("searching offers: %w", err)
	}
	var out struct {
		Offers []Offer `json:"offers"`
	}
	if err := json.Unmarshal(r.Body, &out); err != nil {
		return nil, fmt.Errorf("searching offers: decoding response: %w: %s", err, r.Body)
	}
	return out.Offers, nil
}

// CreateInstance rents an offer and returns the ID of the new instance.
//
// The rent is the one request that must not be abandoned half way: if the API
// rents the instance but the answer never reaches us, the instance bills
// without anyone knowing its ID. The request therefore ignores cancellation of
// ctx, so an interrupted apply still waits for the answer, and it goes through
// c.create, which waits longer for a slow API and only sends it again when it
// was rate limited. When it gets no usable answer all the same, the error
// wraps ErrRentOutcomeUnknown.
func (c *Client) CreateInstance(ctx context.Context, offerID int64, body CreateInstanceJSONRequestBody) (instanceID int64, err error) {
	r, err := c.create.CreateInstanceWithResponse(context.WithoutCancel(ctx), int(offerID), body)
	if err := check(r, err); err != nil {
		var apiErr *APIError
		switch {
		case !errors.As(err, &apiErr) || apiErr.StatusCode >= http.StatusInternalServerError:
			// No answer at all (a network error or a timeout), or one that
			// says the request failed on the server's side, which may have
			// been before or after the offer was rented.
			err = fmt.Errorf("%w: %w", ErrRentOutcomeUnknown, err)
		case hasStatus(err, http.StatusNotFound) || hasStatus(err, http.StatusGone) || hasCode(err, "no_such_ask"):
			// A taken offer answers 404 "no_such_ask"; with cancel_unavail it
			// answers 410 when the instance could not start on it.
			err = fmt.Errorf("%w: %w", ErrOfferUnavailable, err)
		}
		return 0, fmt.Errorf("creating instance from offer %d: %w", offerID, err)
	}
	if r.JSON200 == nil || r.JSON200.NewContract == nil {
		return 0, fmt.Errorf("creating instance from offer %d: %w: no instance ID in response: %s", offerID, ErrRentOutcomeUnknown, r.Body)
	}
	return int64(*r.JSON200.NewContract), nil
}

func (c *Client) ShowInstance(ctx context.Context, instanceID int64) (*Instance, error) {
	r, err := c.ShowInstanceWithResponse(ctx, int(instanceID))
	if err := check(r, err); err != nil {
		return nil, fmt.Errorf("showing instance %d: %w", instanceID, err)
	}
	if r.JSON200 == nil {
		// check() lets every 2xx through. Taking this one for a missing
		// instance would drop an instance from state that may still be rented.
		return nil, fmt.Errorf("showing instance %d: %w (status %d, content type %q): %s", instanceID, errNotJSON,
			r.StatusCode(), r.HTTPResponse.Header.Get("Content-Type"), excerpt(r.Body))
	}
	if r.JSON200.Instances == nil || r.JSON200.Instances.ID == nil {
		return nil, fmt.Errorf("showing instance %d: %w", instanceID, ErrNotFound)
	}
	return r.JSON200.Instances, nil
}

// InstanceSummary is the subset of a listed instance the provider uses.
type InstanceSummary struct {
	ID           int64  `json:"id"`
	Label        string `json:"label"`
	ActualStatus string `json:"actual_status"`
}

// ListInstances returns all instances of the account, following pagination.
func (c *Client) ListInstances(ctx context.Context) ([]InstanceSummary, error) {
	var all []InstanceSummary
	cols := `["id","label","actual_status"]`
	params := &ShowInstancesParams{SelectCols: &cols}
	for {
		r, err := c.ShowInstancesWithResponse(ctx, params)
		if err := check(r, err); err != nil {
			return nil, fmt.Errorf("listing instances: %w", err)
		}
		var page struct {
			Instances []InstanceSummary `json:"instances"`
			NextToken *string           `json:"next_token"`
		}
		if err := json.Unmarshal(r.Body, &page); err != nil {
			return nil, fmt.Errorf("listing instances: decoding response: %w: %s", err, r.Body)
		}
		all = append(all, page.Instances...)
		if page.NextToken == nil || *page.NextToken == "" {
			return all, nil
		}
		params.AfterToken = page.NextToken
	}
}

func (c *Client) DestroyInstance(ctx context.Context, instanceID int64) error {
	r, err := c.DestroyInstanceWithResponse(ctx, int(instanceID), withJSONBody("{}"))
	if err := check(r, err); err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("destroying instance %d: %w", instanceID, err)
	}
	return nil
}

func (c *Client) ManageInstance(ctx context.Context, instanceID int64, body ManageInstanceJSONRequestBody) error {
	r, err := c.ManageInstanceWithResponse(ctx, int(instanceID), body)
	if err := check(r, err); err != nil {
		return fmt.Errorf("managing instance %d: %w", instanceID, err)
	}
	return nil
}

func withJSONBody(body string) RequestEditorFn {
	return func(_ context.Context, req *http.Request) error {
		// GetBody lets net/http replay the body when following a 307/308
		// redirect; without it the redirect response is returned as is.
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(body)), nil
		}
		req.Body, _ = req.GetBody()
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/json")
		return nil
	}
}

func isErrorStatusMsg(msg string) bool {
	return strings.HasPrefix(strings.ToLower(msg), "error")
}

// transient reports whether a failed status poll is worth repeating: the API
// rate limited the request or failed on its side, the request got no whole
// answer (a network error or the HTTP client's timeout), or something in
// front of the API answered in its place.
//
// Which statuses and which network errors can clear by themselves is left to
// the policy that also decides on the retries of a request, see newAPIClient.
// It rules out a 501 and errors like an untrusted certificate, which would
// otherwise be polled until the timeout instead of being reported at once.
func transient(err error) bool {
	var (
		apiErr *APIError
		urlErr *url.Error
		retry  bool
	)
	switch {
	case errors.As(err, &apiErr):
		retry, _ = retryablehttp.DefaultRetryPolicy(context.Background(), &http.Response{StatusCode: apiErr.StatusCode}, nil)
	case errors.As(err, &urlErr):
		// The policy takes the *url.Error itself, not an error that wraps it.
		retry, _ = retryablehttp.DefaultRetryPolicy(context.Background(), nil, urlErr)
	default:
		retry = errors.Is(err, errNotJSON)
	}
	return retry
}

// ReachedIntendedStatus reports whether inst is in the actual status that
// belongs to intendedStatus.
func ReachedIntendedStatus(inst *Instance, intendedStatus string) bool {
	want, ok := actualStatusFor[cmp.Or(intendedStatus, IntendedStatusRunning)]
	return ok && inst.ActualStatus.GetOrEmpty() == want
}

// WaitForIntendedStatus polls the instance until it reaches the actual status
// that belongs to intendedStatus, or is gone for IntendedStatusGone.
//
// Polls that fail transiently are repeated until ctx ends, so ctx should carry
// a deadline: one bad answer in a long wait is no reason to give up on an
// instance that is coming up fine. Any other error ends the wait at once.
func (c *Client) WaitForIntendedStatus(ctx context.Context, instanceID int64, intendedStatus string, terminalActualStatuses []string) (*Instance, error) {
	if intendedStatus == "" {
		intendedStatus = IntendedStatusRunning
	}
	wantActualStatus, ok := actualStatusFor[intendedStatus]
	if !ok && intendedStatus != IntendedStatusGone {
		return nil, fmt.Errorf("waiting for instance %d: unknown intended status %q", instanceID, intendedStatus)
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var last *Instance
	// pollErr is the error of the latest poll if it failed transiently. Such
	// polls are repeated, so without it a wait that ran out of time would
	// not say that it never got an answer.
	var pollErr error
	// context.Cause names the timeout that expired, if the caller set one.
	expired := func() error {
		lastStatus := "none seen"
		if last != nil {
			lastStatus = strconv.Quote(last.ActualStatus.GetOrEmpty())
		}
		if pollErr != nil {
			lastStatus += fmt.Sprintf(", last poll failed (%s)", pollErr)
		}
		return fmt.Errorf("waiting for instance %d to reach intended status %q, last actual status %s: %w", instanceID, intendedStatus, lastStatus, context.Cause(ctx))
	}
	for {
		inst, err := c.ShowInstance(ctx, instanceID)
		if err == nil {
			pollErr = nil
		}
		switch {
		case errors.Is(err, ErrNotFound) && intendedStatus == IntendedStatusGone:
			return last, nil
		case err != nil && ctx.Err() != nil:
			return last, expired()
		case transient(err):
			pollErr = err
		case err != nil:
			return last, err
		case intendedStatus == IntendedStatusGone:
			last = inst
		default:
			last = inst
			actualStatus := inst.ActualStatus.GetOrEmpty()
			if actualStatus == wantActualStatus {
				return inst, nil
			}
			if slices.Contains(terminalActualStatuses, actualStatus) {
				msg := inst.StatusMsg.GetOrEmpty()
				if msg != "" {
					msg = ": " + msg
				}
				return inst, fmt.Errorf("instance %d entered actual status %q and will not reach %q%s", instanceID, actualStatus, wantActualStatus, msg)
			}
			// A host that fails to start the instance (e.g. "Error: GPU
			// error, unable to start instance.") only reports it in
			// status_msg and leaves actual_status at loading forever.
			if wantActualStatus == ActualStatusRunning && isErrorStatusMsg(inst.StatusMsg.GetOrEmpty()) {
				return inst, fmt.Errorf("instance %d failed to start: %s", instanceID, inst.StatusMsg.GetOrEmpty())
			}
		}

		select {
		case <-ctx.Done():
			return last, expired()
		case <-ticker.C:
		}
	}
}

type SSHKey struct {
	ID        int64
	UserID    int64
	PublicKey string
	CreatedAt time.Time
}

type sshKeyJSON struct {
	ID        int64    `json:"id"`
	UserID    int64    `json:"user_id"`
	PublicKey string   `json:"public_key"`
	Key       string   `json:"key"`
	CreatedAt unixTime `json:"created_at"`
}

func (k sshKeyJSON) sshKey() SSHKey {
	return SSHKey{
		ID:        k.ID,
		UserID:    k.UserID,
		PublicKey: cmp.Or(k.PublicKey, k.Key),
		CreatedAt: k.CreatedAt.Time,
	}
}

func (c *Client) CreateSSHKey(ctx context.Context, publicKey string) (SSHKey, error) {
	r, err := readResponse(c.create.CreateSSHKey(ctx, CreateSSHKeyJSONRequestBody{SSHKey: publicKey}))
	if err := check(r, err); err != nil {
		return SSHKey{}, fmt.Errorf("creating ssh key: %w", err)
	}
	var body struct {
		Key *sshKeyJSON `json:"key"`
	}
	if err := json.Unmarshal(r.body, &body); err != nil {
		return SSHKey{}, fmt.Errorf("creating ssh key: decoding response: %w: %s", err, r.body)
	}
	if body.Key == nil {
		return SSHKey{}, fmt.Errorf("creating ssh key: no key in response: %s", r.body)
	}
	k := body.Key.sshKey()
	k.PublicKey = cmp.Or(k.PublicKey, publicKey)
	return k, nil
}

func (c *Client) ListSSHKeys(ctx context.Context) ([]SSHKey, error) {
	r, err := readResponse(c.GetSSHKeysUser(ctx, &GetSSHKeysUserParams{Authorization: c.bearer}))
	switch err := check(r, err); {
	case errors.Is(err, ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("listing ssh keys: %w", err)
	}
	var body []sshKeyJSON
	if err := json.Unmarshal(r.body, &body); err != nil {
		return nil, fmt.Errorf("listing ssh keys: decoding response: %w: %s", err, r.body)
	}
	keys := make([]SSHKey, 0, len(body))
	for _, k := range body {
		keys = append(keys, k.sshKey())
	}
	return keys, nil
}

type unixTime struct{ time.Time }

func (t *unixTime) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err == nil {
		whole, frac := math.Modf(secs)
		t.Time = time.Unix(int64(whole), int64(math.Round(frac*1e9))).UTC()
		return nil
	}
	return json.Unmarshal(b, &t.Time)
}

type rawResponse struct {
	status int
	body   []byte
}

func (r rawResponse) StatusCode() int { return r.status }
func (r rawResponse) GetBody() []byte { return r.body }

func readResponse(rsp *http.Response, err error) (rawResponse, error) {
	if err != nil {
		return rawResponse{}, err
	}
	defer func() { _ = rsp.Body.Close() }()
	body, err := io.ReadAll(rsp.Body)
	if err != nil {
		return rawResponse{}, fmt.Errorf("reading response body: %w", err)
	}
	return rawResponse{status: rsp.StatusCode, body: body}, nil
}

func (c *Client) UpdateSSHKey(ctx context.Context, id int64, publicKey string) error {
	r, err := c.UpdateSSHKeyWithResponse(ctx, int(id), UpdateSSHKeyJSONRequestBody{SSHKey: publicKey})
	if err := check(r, err); err != nil {
		return fmt.Errorf("updating ssh key %d: %w", id, err)
	}
	return nil
}

func (c *Client) DeleteSSHKey(ctx context.Context, id int64) error {
	r, err := c.DeleteSSHKeyWithResponse(ctx, id)
	if err := check(r, err); err != nil && !errors.Is(err, ErrNotFound) && !hasCode(err, "no_ssh_key") {
		return fmt.Errorf("deleting ssh key %d: %w", id, err)
	}
	return nil
}
