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
	// failDestroys is how many destroy requests fail before one succeeds.
	failDestroys int
	// createSSHKeyDelay delays the response to registering a key.
	createSSHKeyDelay time.Duration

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
	if f.failDestroys > 0 {
		f.failDestroys--
		writeJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "msg": "host unreachable"})
		return
	}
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

// A create that times out destroys the instance it rented and leaves nothing
// in state.
func TestAccInstanceResourceCreateTimeoutDestroysInstance(t *testing.T) {
	api := newFakeVastAPI(t)
	api.instanceStatus = "loading" // never becomes ready

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      fakeInstanceConfig(`timeouts { create = "1s" }`),
			ExpectError: regexp.MustCompile(`(?s)Timed out creating instance.*create timeout of 1s reached.*was destroyed`),
		}},
	})

	if left := api.get(func() int { return len(api.instances) }); left != 0 {
		t.Errorf("%d instance(s) left rented after the create timed out", left)
	}
	// One destroy, from the cleanup. A second one would mean the instance was
	// still in state and the post-test destroy had to remove it.
	if calls := api.get(func() int { return api.destroyCalls }); calls != 1 {
		t.Errorf("got %d destroy requests, want 1", calls)
	}
}

// When the cleanup after a timed out create fails, the instance stays in
// state so that the next destroy still removes it.
func TestAccInstanceResourceCreateTimeoutKeepsInstanceInStateWhenDestroyFails(t *testing.T) {
	api := newFakeVastAPI(t)
	api.instanceStatus = "loading"
	api.failDestroys = 1

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      fakeInstanceConfig(`timeouts { create = "1s" }`),
			ExpectError: regexp.MustCompile(`(?s)Timed out creating instance, and destroying it failed.*host unreachable.*kept in\s+state`),
		}},
	})

	// The failed cleanup plus the post-test destroy of the tracked instance.
	if calls := api.get(func() int { return api.destroyCalls }); calls != 2 {
		t.Errorf("got %d destroy requests, want 2", calls)
	}
	if left := api.get(func() int { return len(api.instances) }); left != 0 {
		t.Errorf("%d instance(s) left rented after the post-test destroy", left)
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
				  create = "40m"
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

// A create that times out deletes the key the API registered in the meantime
// and leaves nothing in state.
func TestAccSshKeyResourceCreateTimeoutDeletesKey(t *testing.T) {
	api := newFakeVastAPI(t)
	api.createSSHKeyDelay = 200 * time.Millisecond

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      fakeSSHKeyConfig(`timeouts { create = "10ms" }`),
			ExpectError: regexp.MustCompile(`(?s)Timed out creating SSH key.*create timeout of 10ms reached.*was deleted`),
		}},
	})

	if left := api.get(func() int { return len(api.sshKeys) }); left != 0 {
		t.Errorf("%d SSH key(s) left registered after the create timed out", left)
	}
	// One delete, from the cleanup; see the instance test.
	if calls := api.get(func() int { return api.deleteSSHKeyCalls }); calls != 1 {
		t.Errorf("got %d delete requests, want 1", calls)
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
