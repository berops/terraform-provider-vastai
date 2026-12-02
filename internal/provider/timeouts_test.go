package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// The tests in this file run the real provider through Terraform against
// fakeVastAPI, so they can make an operation time out without renting anything.

// fakeVastAPI implements the endpoints the two resources use.
type fakeVastAPI struct {
	mu sync.Mutex

	// instanceStatus is the actual_status every instance reports.
	instanceStatus string
	// createSSHKeyDelay delays the response to registering a key.
	createSSHKeyDelay time.Duration
	// destroyDelay delays the response to destroying an instance.
	destroyDelay time.Duration

	nextID    int
	instances map[int]bool
	sshKeys   map[int]string

	destroyCalls      int
	manageCalls       int
	deleteSSHKeyCalls int
	updateSSHKeyCalls int
}

// newFakeVastAPI starts the fake and points the provider at it.
func newFakeVastAPI(t *testing.T) *fakeVastAPI {
	t.Helper()
	f := &fakeVastAPI{
		instanceStatus: "running",
		nextID:         100,
		instances:      map[int]bool{},
		sshKeys:        map[int]string{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v0/asks/{id}", f.createInstance)
	mux.HandleFunc("GET /api/v0/instances/{id}", f.showInstance)
	mux.HandleFunc("PUT /api/v0/instances/{id}", f.manageInstance)
	mux.HandleFunc("DELETE /api/v0/instances/{id}", f.destroyInstance)
	mux.HandleFunc("POST /api/v0/ssh", f.createSSHKey)
	mux.HandleFunc("GET /api/v0/ssh", f.listSSHKeys)
	mux.HandleFunc("PUT /api/v0/ssh/{id}", f.updateSSHKey)
	mux.HandleFunc("DELETE /api/v0/ssh/{id}", f.deleteSSHKey)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		r.URL.Path = strings.TrimSuffix(r.URL.Path, "/")
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	t.Setenv("VASTAI_API_URL", srv.URL)
	t.Setenv("VASTAI_API_KEY", "fake")
	return f
}

func (f *fakeVastAPI) get(read func() int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return read()
}

func (f *fakeVastAPI) set(write func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	write()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func pathID(r *http.Request) int {
	id, _ := strconv.Atoi(r.PathValue("id"))
	return id
}

func (f *fakeVastAPI) createInstance(w http.ResponseWriter, _ *http.Request) {
	f.nextID++
	f.instances[f.nextID] = true
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "new_contract": f.nextID})
}

func (f *fakeVastAPI) showInstance(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	if !f.instances[id] {
		writeJSON(w, http.StatusNotFound, map[string]any{"success": false, "error": "no_such_instance"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"instances": map[string]any{
		"id": id, "actual_status": f.instanceStatus, "intended_status": "running",
	}})
}

func (f *fakeVastAPI) manageInstance(w http.ResponseWriter, _ *http.Request) {
	f.manageCalls++
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (f *fakeVastAPI) destroyInstance(w http.ResponseWriter, r *http.Request) {
	f.destroyCalls++
	time.Sleep(f.destroyDelay)
	delete(f.instances, pathID(r))
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (f *fakeVastAPI) createSSHKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SSHKey string `json:"ssh_key"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	time.Sleep(f.createSSHKeyDelay)
	f.nextID++
	f.sshKeys[f.nextID] = body.SSHKey
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "key": map[string]any{
		"id": f.nextID, "user_id": 1, "public_key": body.SSHKey, "created_at": 1700000000,
	}})
}

func (f *fakeVastAPI) listSSHKeys(w http.ResponseWriter, _ *http.Request) {
	keys := []map[string]any{}
	for id, key := range f.sshKeys {
		keys = append(keys, map[string]any{"id": id, "user_id": 1, "public_key": key, "created_at": 1700000000})
	}
	writeJSON(w, http.StatusOK, keys)
}

func (f *fakeVastAPI) updateSSHKey(w http.ResponseWriter, _ *http.Request) {
	f.updateSSHKeyCalls++
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (f *fakeVastAPI) deleteSSHKey(w http.ResponseWriter, r *http.Request) {
	f.deleteSSHKeyCalls++
	delete(f.sshKeys, pathID(r))
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// shortenTimeout lowers one of the default timeouts for the test. The
// timeouts block takes whole minutes only, too long to wait for in a test.
func shortenTimeout(t *testing.T, timeout *time.Duration, d time.Duration) {
	t.Helper()
	old := *timeout
	*timeout = d
	t.Cleanup(func() { *timeout = old })
}

func fakeInstanceConfig(timeouts string) string {
	return fmt.Sprintf(
		`resource "vastai_instance" "test" {
		  offer_id = 1
		  image    = "example/image"
		  %s
		}`, timeouts)
}

func fakeSSHKeyConfig(timeouts string) string {
	return fmt.Sprintf(
		`resource "vastai_ssh_key" "test" {
		  public_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFake fake"
		  %s
		}`, timeouts)
}

// A create that times out fails but keeps the rented instance in state as
// tainted, so the next apply replaces it and nothing is left behind untracked.
func TestAccInstanceResourceCreateTimeoutTaintsInstance(t *testing.T) {
	api := newFakeVastAPI(t)
	api.instanceStatus = "loading" // never becomes ready
	shortenTimeout(t, &defaultCreateTimeout, time.Second)

	config := fakeInstanceConfig("")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      config,
				ExpectError: regexp.MustCompile(`(?s)create timeout of 1s reached.*kept in\s+state\s+as\s+tainted`),
			},
			{
				PreConfig: func() {
					// The provider must not have destroyed anything on its own.
					if calls := api.get(func() int { return api.destroyCalls }); calls != 0 {
						t.Errorf("got %d destroy requests after the create timed out, want 0", calls)
					}
					api.set(func() { api.instanceStatus = "running" })
				},
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccInstanceResourceName, plancheck.ResourceActionReplace)},
				},
			},
		},
	})

	// The replacement destroyed the timed out instance, the post-test destroy
	// the one that replaced it.
	if calls := api.get(func() int { return api.destroyCalls }); calls != 2 {
		t.Errorf("got %d destroy requests, want 2", calls)
	}
	if left := api.get(func() int { return len(api.instances) }); left != 0 {
		t.Errorf("%d instance(s) left rented after destroy", left)
	}
}

// The configured timeouts survive a failed create: the instance it leaves
// tainted is destroyed with the configured delete timeout, not the default.
func TestAccInstanceResourceTaintedInstanceKeepsTimeouts(t *testing.T) {
	api := newFakeVastAPI(t)
	api.instanceStatus = "loading" // never becomes ready
	api.destroyDelay = 100 * time.Millisecond
	shortenTimeout(t, &defaultCreateTimeout, time.Second)
	// Too short for the destroy request, so the destroy only succeeds with
	// the configured timeout.
	shortenTimeout(t, &defaultDeleteTimeout, time.Millisecond)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      fakeInstanceConfig(`timeouts { delete = "1m" }`),
				ExpectError: regexp.MustCompile(`create timeout of 1s reached`),
			},
			{
				PreConfig: func() { api.set(func() { api.instanceStatus = "running" }) },
				Config: fakeInstanceConfig(`timeouts {
				  create = "1m"
				  delete = "1m"
				}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccInstanceResourceName, plancheck.ResourceActionReplace)},
				},
			},
		},
	})

	if left := api.get(func() int { return len(api.instances) }); left != 0 {
		t.Errorf("%d instance(s) left rented after destroy", left)
	}
}

// The timeouts block applies cleanly, and editing it alone updates in place
// without touching the instance.
func TestAccInstanceResourceTimeoutsBlock(t *testing.T) {
	api := newFakeVastAPI(t)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fakeInstanceConfig(`timeouts {
				  create = "20m"
				  delete = "5m"
				}`),
			},
			{
				Config: fakeInstanceConfig(`timeouts {
				  create = "300m"
				  read   = "1m"
				  update = "10m"
				  delete = "5m"
				}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccInstanceResourceName, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: fakeInstanceConfig(""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccInstanceResourceName, plancheck.ResourceActionUpdate)},
				},
			},
		},
	})

	if calls := api.get(func() int { return api.manageCalls }); calls != 0 {
		t.Errorf("got %d manage requests for timeouts-only changes, want 0", calls)
	}
	if left := api.get(func() int { return len(api.instances) }); left != 0 {
		t.Errorf("%d instance(s) left rented after destroy", left)
	}
}

// A create that times out fails but keeps the key the API registered in the
// meantime in state as tainted, so the next apply replaces it.
func TestAccSshKeyResourceCreateTimeoutTaintsKey(t *testing.T) {
	api := newFakeVastAPI(t)
	api.createSSHKeyDelay = 200 * time.Millisecond
	shortenTimeout(t, &defaultCreateTimeout, 10*time.Millisecond)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      fakeSSHKeyConfig(""),
				ExpectError: regexp.MustCompile(`(?s)Timed out creating SSH key.*create timeout of 10ms reached.*kept in\s+state\s+as\s+tainted`),
			},
			{
				PreConfig: func() {
					// The provider must not have deleted anything on its own.
					if calls := api.get(func() int { return api.deleteSSHKeyCalls }); calls != 0 {
						t.Errorf("got %d delete requests after the create timed out, want 0", calls)
					}
				},
				// The API is still slower than the shortened default, so this
				// only succeeds if the configured timeout overrides it.
				Config: fakeSSHKeyConfig(`timeouts { create = "1m" }`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccSshKeyResourceName, plancheck.ResourceActionReplace)},
				},
			},
		},
	})

	// The replacement deleted the timed out key, the post-test destroy the
	// one that replaced it.
	if calls := api.get(func() int { return api.deleteSSHKeyCalls }); calls != 2 {
		t.Errorf("got %d delete requests, want 2", calls)
	}
	if left := api.get(func() int { return len(api.sshKeys) }); left != 0 {
		t.Errorf("%d SSH key(s) left registered after destroy", left)
	}
}

// The timeouts block applies cleanly, and editing it alone updates in place
// without touching the key.
func TestAccSshKeyResourceTimeoutsBlock(t *testing.T) {
	api := newFakeVastAPI(t)

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fakeSSHKeyConfig(`timeouts { create = "1m" }`),
			},
			{
				Config: fakeSSHKeyConfig(`timeouts {
				  create = "2m"
				  read   = "1m"
				  update = "1m"
				  delete = "1m"
				}`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply:             []plancheck.PlanCheck{plancheck.ExpectResourceAction(testAccSshKeyResourceName, plancheck.ResourceActionUpdate)},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})

	if calls := api.get(func() int { return api.updateSSHKeyCalls }); calls != 0 {
		t.Errorf("got %d update requests for a timeouts-only change, want 0", calls)
	}
	if left := api.get(func() int { return len(api.sshKeys) }); left != 0 {
		t.Errorf("%d SSH key(s) left registered after destroy", left)
	}
}

// Timeouts are whole minutes only, every other duration is rejected at plan
// time for both resources.
func TestAccTimeoutsAcceptOnlyMinutes(t *testing.T) {
	newFakeVastAPI(t)

	var steps []resource.TestStep
	for _, config := range []func(string) string{fakeInstanceConfig, fakeSSHKeyConfig} {
		for _, value := range []string{"90s", "1h", "1h30m", "1m30s", "0m", "1.5m", "45", "301m", "1000m", "999999999m"} {
			steps = append(steps, resource.TestStep{
				Config:      config(fmt.Sprintf(`timeouts { create = %q }`, value)),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile(`must be a whole number of\s+minutes`),
			})
		}
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    steps,
	})
}
