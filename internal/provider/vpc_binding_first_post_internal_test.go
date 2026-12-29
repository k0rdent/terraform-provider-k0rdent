package provider

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	plannedVPCUID = "00000000-0000-4000-8000-0000000000aa"
	anotherVPCUID = "00000000-0000-4000-8000-0000000000bb"
)

// waitedForVPC is a VPC that changes while a new binding waits for the lock of
// another one.
type waitedForVPC struct {
	t      *testing.T
	mu     sync.Mutex
	body   map[string]any // nil once the VPC is gone
	looked chan struct{}  // closed by the first read
	reads  int
	// settlesIn is the number of reads after which a rendering VPC is active.
	settlesIn int
	// sentIn has the VPC's state at each POST.
	sentIn []any
	// onPost changes the VPC while a POST is under way, and returns the status
	// to answer with.
	onPost func() int
}

func newWaitedForVPC(t *testing.T) *waitedForVPC {
	return &waitedForVPC{t: t, looked: make(chan struct{}), onPost: func() int { return http.StatusAccepted }, body: map[string]any{
		"id": "v1", "uid": plannedVPCUID, "state": settledState, "securityGroups": []any{"default"},
	}}
}

func (v *waitedForVPC) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if !strings.HasSuffix(req.URL.Path, "/vpcs/v1") {
		v.answer(w, map[string]any{"securityGroups": []any{}, "totalCount": 0})
		return
	}
	if v.body == nil {
		if req.Method == http.MethodPost {
			v.sentIn = append(v.sentIn, "gone")
		}
		writeTestError(v.t, w, http.StatusNotFound, "VPC not found")
		return
	}
	if req.Method == http.MethodPost {
		var sent struct {
			SecurityGroups []any `json:"securityGroups"`
		}
		if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
			v.t.Errorf("decode: %v", err)
		}
		v.sentIn = append(v.sentIn, v.body["state"])
		v.body["securityGroups"] = sent.SecurityGroups
		if status := v.onPost(); status != http.StatusAccepted {
			writeTestError(v.t, w, status, "not now")
			return
		}
		w.WriteHeader(http.StatusAccepted)
		v.answer(w, v.body)
		return
	}
	if v.reads++; v.reads == 1 {
		defer close(v.looked)
	}
	if v.settlesIn > 0 {
		if v.settlesIn--; v.settlesIn == 0 {
			v.body["state"] = settledState
		}
	}
	v.answer(w, v.body)
}

func (v *waitedForVPC) answer(w http.ResponseWriter, body map[string]any) {
	if err := json.NewEncoder(w).Encode(body); err != nil {
		v.t.Errorf("write: %v", err)
	}
}

// bindWhileItChanges runs a create that reads the VPC and then waits for the
// lock. The VPC changes before the create gets it.
func bindWhileItChanges(t *testing.T, vpc *waitedForVPC, change func(*waitedForVPC)) resource.CreateResponse {
	t.Helper()
	ts := httptest.NewServer(vpc)
	defer ts.Close()
	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute))
	release := vpcBindingsOf(r.meta).hold(clusterTarget{region: "test", project: "test"}, "v1")
	defer release()
	created := make(chan resource.CreateResponse, 1)
	go func() { created <- runBindingCreateOnV1(t, r) }()
	select {
	case <-vpc.looked:
	case resp := <-created:
		t.Fatalf("the create ended before it read the VPC: %v", resp.Diagnostics)
	}
	vpc.mu.Lock()
	change(vpc)
	vpc.mu.Unlock()
	release()
	return <-created
}

// Another binding can hold the lock for minutes. What the create saw before it
// waited doesn't say which VPC has the name now, so it looks again before its
// first POST.
func TestABindingCreateChecksTheVPCUnderItsLock(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(*waitedForVPC)
		says   []string
	}{
		"another VPC": {
			change: func(v *waitedForVPC) { v.body["uid"] = anotherVPCUID },
			says:   []string{"another VPC", plannedVPCUID, anotherVPCUID, "Plan again"},
		},
		"no UID any more": {
			change: func(v *waitedForVPC) { delete(v.body, "uid") },
			says:   []string{"no UID", "apply again"},
		},
		"gone": {
			change: func(v *waitedForVPC) { v.body = nil },
			says:   []string{`VPC "v1" doesn't exist`},
		},
		"being deleted": {
			change: func(v *waitedForVPC) { v.body["state"] = "deleting" },
			says:   []string{"being deleted", "Plan again"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vpc := newWaitedForVPC(t)
			resp := bindWhileItChanges(t, vpc, tc.change)
			if len(vpc.sentIn) != 0 {
				t.Errorf("sent %d POSTs, want none", len(vpc.sentIn))
			}
			if !resp.Diagnostics.HasError() {
				t.Error("the create succeeded")
			}
			if !resp.State.Raw.IsNull() {
				t.Error("the create saved a row")
			}
			containsAll(t, "the refusal", diagText(resp.Diagnostics), tc.says...)
		})
	}
}

// TestABindingCreateWaitsForTheBindingBeforeIt checks that the provider waits
// for the VPC to finish rendering the previous binding. The platform rejects a
// POST during that time.
func TestABindingCreateWaitsForTheBindingBeforeIt(t *testing.T) {
	t.Parallel()
	const readsWhileRendering = 3
	for name, change := range map[string]func(*waitedForVPC){
		"settled": func(*waitedForVPC) {},
		"still rendering": func(v *waitedForVPC) {
			v.body["state"] = "updating"
			v.settlesIn = readsWhileRendering
		},
		"left failed": func(v *waitedForVPC) { v.body["state"] = failedState },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vpc := newWaitedForVPC(t)
			resp := bindWhileItChanges(t, vpc, func(v *waitedForVPC) {
				change(v)
				v.body["securityGroups"] = []any{"another"}
			})
			if len(vpc.sentIn) != 1 || vpc.sentIn[0] == "updating" {
				t.Errorf("sent POSTs while the VPC was %v, want one once it had settled", vpc.sentIn)
			}
			if held := heldUID(t.Context(), resp.Private); held != plannedVPCUID {
				t.Errorf("recorded the UID %q, want %q", held, plannedVPCUID)
			}
		})
	}
}

// Without a UID, a later refresh or destroy can't tell this VPC from the next
// one with its name.
func TestABindingCreateNeedsTheUIDOfItsVPC(t *testing.T) {
	t.Parallel()
	for _, state := range []string{settledState, "creating", failedState} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			vpc := newWaitedForVPC(t)
			delete(vpc.body, "uid")
			vpc.body["state"] = state
			vpc.settlesIn = 2
			before := maps.Clone(vpc.body)
			ts := httptest.NewServer(vpc)
			defer ts.Close()
			resp := runBindingCreateOnV1(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, ts.URL, time.Minute)))
			if len(vpc.sentIn) != 0 {
				t.Errorf("sent %d POSTs to %v, want none", len(vpc.sentIn), before)
			}
			if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
				t.Errorf("want an error and no row, got %v and %v", resp.Diagnostics, resp.State.Raw)
			}
			containsAll(t, "the refusal", diagText(resp.Diagnostics), "no UID", "Nothing was sent", "apply again")
		})
	}
}

// TestABindingCreateWhoseVPCChangesUnderItsPOST checks the diagnostic when the
// VPC changes after a POST. Even a refusal can leave it unclear which VPC
// received the groups.
func TestABindingCreateWhoseVPCChangesUnderItsPOST(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		says   []string
	}{
		"the receipt names another VPC":  {http.StatusAccepted, []string{"The VPC changed while", "had sent the groups", "plan again"}},
		"rate limited, then another VPC": {http.StatusTooManyRequests, []string{"before sending it again stopped it", "a different VPC UID"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			vpc := newWaitedForVPC(t)
			vpc.onPost = func() int {
				vpc.body["uid"] = anotherVPCUID
				return tc.status
			}
			ts := httptest.NewServer(vpc)
			defer ts.Close()
			client, err := k0rdent.New(ts.URL, k0rdent.WithTransport(noWaitRetry(testTransport(t))))
			if err != nil {
				t.Fatal(err)
			}
			resp := runBindingCreateOnV1(t, withMeta(&vpcSecurityGroupsResource{}, &Meta{Client: client, Region: "test", Project: "test",
				Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond}}))
			if len(vpc.sentIn) != 1 {
				t.Errorf("sent %d POSTs, want one", len(vpc.sentIn))
			}
			if !resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
				t.Errorf("want an error and no row, got %v and %v", resp.Diagnostics, resp.State.Raw)
			}
			text := diagText(resp.Diagnostics)
			if strings.Contains(text, "Nothing was sent") {
				t.Errorf("the error hides the POST: %s", text)
			}
			containsAll(t, "the error", text, tc.says...)
		})
	}
}
