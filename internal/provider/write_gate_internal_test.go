package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// decodeAs builds an observation the way the platform's JSON does.
func decodeAs[T any](t *testing.T, body map[string]any) *T {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	out := new(T)
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// A release waits its turn, and another caller can resize the pool meanwhile.
// It's sent only while it leaves the pool at its configured size.
func TestAReleaseIsSentOnlyWhileItFits(t *testing.T) {
	t.Parallel()
	release := releasedHosts{"inst-1": {pool: "gpu"}}
	want := map[string]int64{"gpu": 2, "cpu": 1}
	group := func(gpu, cpu int) map[string]any {
		body := deletingGroupBody("active")
		body["nodePools"] = []any{
			map[string]any{"nodePool": "gpu", "desiredCount": 3, "readyCount": gpu, "notReadyCount": 0},
			map[string]any{"nodePool": "cpu", "desiredCount": 1, "readyCount": cpu, "notReadyCount": 0},
		}
		return body
	}
	uncounted := deletingGroupBody("active")
	uncounted["nodePools"] = []any{map[string]any{"nodePool": "gpu", "desiredCount": 3}}
	for name, tc := range map[string]struct {
		live map[string]any
		want string
	}{
		"unchanged":              {group(3, 1), ""},
		"another pool resized":   {group(3, 4), ""},
		"already released":       {group(2, 1), errReleaseReached.Error()},
		"grown by another":       {group(4, 1), "now holds 4 hosts"},
		"shrunk below by others": {group(1, 1), "now holds 1 hosts"},
		"no live counts":         {uncounted, errGroupCountsMissing.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := release.fits(decodeAs[instancegroup.Group](t, tc.live), want)
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("fits = %v, want %q", err, tc.want)
			}
		})
	}
}

// Only a metadata PATCH may go to a cluster that is still updating.
func TestAnUpdateIsSentOnlyToASettledCluster(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state        string
		metadataOnly bool
		sent         bool
	}{
		{"active", false, true},
		{"active", true, true},
		{"updating", true, true},
		{"updating", false, false},
		{"creating", false, false},
		{"creating", true, false},
		{"failed", false, false},
		{"failed", true, false},
	} {
		u := &clusterUpdate{metadataOnly: tc.metadataOnly}
		got := decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "uid": identityHeld, "state": tc.state})
		err := u.allowUpdateWrite(t.Context(), *got)
		if (err == nil) != tc.sent || err != nil && !strings.Contains(err.Error(), "has not settled") {
			t.Errorf("a write to a cluster in %q, metadata only %t: %v, want sent %t", tc.state, tc.metadataOnly, err, tc.sent)
		}
	}
}

// A create answer the provider can't read can still name an ID. When the list
// showed that ID before the create, it's someone else's subscription.
func TestAWebhookCreateNeverTakesAnIDListedBeforeIt(t *testing.T) {
	t.Parallel()
	posts := 0
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost {
			posts++
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": testSubscriptionID, "created_at": "unreadable"})
			return
		}
		writeJSON(w, map[string]any{"subscriptions": []any{map[string]any{
			"id": testSubscriptionID, "url": "https://hooks.example.test/someone-else", "event_types": []string{},
			"secret_version": 1, "is_active": true, "created_at": "2026-10-10T00:00:00Z",
		}}})
	}))
	r := withMeta(&webhookSubscriptionResource{}, &Meta{Client: client})
	resp := createSubscription(t, r)
	empty, _ := testValue(t, r, nil)
	if posts != 1 || !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(empty) {
		t.Errorf("after %d creates state holds %q with %s, want a failed create and nothing in state",
			posts, stateID(t, resp.State), diagText(resp.Diagnostics))
	}
	if pending, _ := webhookPendingCreateKey.get(t.Context(), resp.Private); pending != "" {
		t.Errorf("the other subscription %q is recorded as a pending create", pending)
	}
}

// A rename's delete and a pending receipt change can reach one cluster at the
// same time, so the change waits for its turn before it writes.
func TestAReceiptRotationTakesTurnsWithOtherAddresses(t *testing.T) {
	t.Parallel()
	const token = "rotated-token"
	var mu sync.Mutex
	patches, tags := 0, map[string]any{createTokenTag(): token, derivedOwnershipTag: "old"}
	client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if req.Method == http.MethodPatch {
			patches++
			var sent struct{ Tags map[string]any }
			if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
				t.Error(err)
			}
			tags = sent.Tags
		}
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": "active", "tags": tags,
			"selfLink": "/v1/regions/test/projects/test/compute/clusters/c1"})
	}))
	r := withMeta(&clusterResource{}, &Meta{Client: client, derivedIDs: &derivedCreateIDs{},
		Endpoint: "https://api.example.test", Wait: waitConfig{Timeout: 100 * time.Millisecond, Interval: time.Microsecond}})
	h := heldTestCluster(r, identityHeld)
	rotate := func() diag.Diagnostics {
		resp := &resource.UpdateResponse{State: testClusterState(t, "c1", "t")}
		freshPrivate(t, &resp.Private, nil)
		ds := clusterReceiptRotationKey.set(t.Context(), resp.Private, clusterReceiptRotation{Receipt: "new", TagDigest: tokenDigest(token)})
		ds.Append(ownershipReceiptKey.set(t.Context(), resp.Private, "old")...)
		if ds.HasError() {
			t.Fatal(ds)
		}
		u := &clusterUpdate{r: r, h: h, resp: resp}
		u.finishReceiptRotation(t.Context(), &clusterModel{State: types.StringValue("active")}, &ds)
		return ds
	}

	release, err := takeHandoff(withHandoff(t.Context(), r.meta, derivedIDScope{h.target, clusterResourceSuffix}, h.id))
	if err != nil {
		t.Fatal(err)
	}
	ds := rotate()
	release()
	if patches != 0 || !strings.Contains(diagText(ds), errHandoffWait.Error()) {
		t.Fatalf("sent %d changes while another address was writing: %s", patches, diagText(ds))
	}
	if ds := rotate(); ds.HasError() || patches != 1 || tags[derivedOwnershipTag] != "new" {
		t.Errorf("after the other address finished, %d changes sent, receipt %v: %s", patches, tags[derivedOwnershipTag], diagText(ds))
	}
}
