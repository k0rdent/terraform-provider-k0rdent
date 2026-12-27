package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// busyFake is a networking API that refuses a write the way the contract
// says it does while something the write depends on is mid-change: 409 with
// details[].reason CONFLICT_IN_USE, nothing written.
type busyFake struct {
	t  *testing.T
	mu sync.Mutex
	// reads is what each GET path answers, one state per read, the last one
	// repeating. A path with none answers 404, and so does a read of gone.
	reads map[string][]string
	// extra is merged into every GET of a path, for the fields a read needs.
	extra map[string]map[string]any
	// refusals is how many writes to a path are refused before one is taken.
	refusals map[string]int
	// reason is the details[].reason a path's refusal carries,
	// CONFLICT_IN_USE when unset.
	reason map[string]string
	writes map[string]int
	// Record writes and missing reads so a retry can be checked against the preceding 404.
	events []string
	// created holds what an accepted create made, by its own path.
	created map[string]map[string]any
}

func newBusyFake(t *testing.T) *busyFake {
	return &busyFake{
		t: t, reads: map[string][]string{}, extra: map[string]map[string]any{},
		refusals: map[string]int{}, writes: map[string]int{}, created: map[string]map[string]any{},
		reason: map[string]string{},
	}
}

func (f *busyFake) serve() *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(f.handle))
	f.t.Cleanup(server.Close)
	return server
}

func (f *busyFake) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := r.URL.Path
	if r.Method == http.MethodGet {
		f.read(w, path)
		return
	}

	f.events = append(f.events, r.Method+" "+path)
	f.writes[path]++
	if f.refusals[path] > 0 {
		f.refusals[path]--
		reason := f.reason[path]
		if reason == "" {
			reason = "CONFLICT_IN_USE"
		}
		f.answer(w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": 409, "status": "CONFLICT", "message": "not in a state that accepts this change",
			"details": []any{map[string]any{"reason": reason}},
		}})
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.t.Errorf("read the write to %s: %v", path, err)
	}
	switch {
	case strings.HasSuffix(path, "/peerings") || strings.HasSuffix(path, "/subnets") ||
		strings.HasSuffix(path, "/security-groups"):
		made := map[string]any{"state": "active", "uid": "00000000-0000-4000-8000-0000000000dd"}
		for k, v := range body {
			made[k] = v
		}
		id, ok := body["id"].(string)
		if !ok {
			f.t.Errorf("the create to %s named no id", path)
		}
		f.created[path+"/"+id] = made
		f.answer(w, http.StatusCreated, made)
	case r.Method == http.MethodPost:
		// setVPCSecurityGroups: the binding is committed and renders.
		f.extra[path]["securityGroups"] = body["securityGroups"]
		f.reads[path] = []string{"updating", "active"}
		f.answer(w, http.StatusAccepted, f.body(path, "updating"))
	default:
		f.reads[path] = []string{"updating", "active"}
		f.answer(w, http.StatusOK, f.body(path, "updating"))
	}
}

func (f *busyFake) read(w http.ResponseWriter, path string) {
	if made, ok := f.created[path]; ok {
		f.answer(w, http.StatusOK, made)
		return
	}
	if path == nearVPC && f.refusals[path] > 0 && f.extra[path]["uid"] == identityHeld && f.writes[path] == 0 {
		f.answer(w, http.StatusOK, f.body(path, "active"))
		return
	}
	states := f.reads[path]
	if len(states) == 0 || states[0] == gone {
		if len(states) > 1 {
			f.reads[path] = states[1:]
		}
		if path != groupsPath { // The events are about the group, not the list beside it.
			f.events = append(f.events, "404 "+path)
		}
		f.answer(w, http.StatusNotFound, map[string]any{"error": map[string]any{
			"code": 404, "status": "NOT_FOUND", "message": "not found",
			"details": []any{map[string]any{"reason": "NOT_FOUND"}},
		}})
		return
	}
	state := states[0]
	if len(states) > 1 {
		f.reads[path] = states[1:]
	}
	f.answer(w, http.StatusOK, f.body(path, state))
}

func (f *busyFake) body(path, state string) map[string]any {
	out := map[string]any{"id": path[strings.LastIndex(path, "/")+1:], "state": state, "selfLink": path}
	for k, v := range f.extra[path] {
		out[k] = v
	}
	return out
}

func (f *busyFake) answer(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		f.t.Errorf("write: %v", err)
	}
}

func (f *busyFake) sent(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[path]
}

// gone is a read that answers 404, for a resource a test deletes partway.
const gone = "gone"

const (
	nearVPC    = "/v1/regions/test/projects/test/networking/vpcs/near"
	peerings   = nearVPC + "/peerings"
	farVPC     = "/v1/regions/test/projects/other/networking/vpcs/far"
	sameVPC    = "/v1/regions/test/projects/test/networking/vpcs/beside"
	subnets    = "/v1/regions/test/projects/test/networking/networks/n1/subnets"
	poolPath   = "/v1/regions/test/networking/address-pools/pool-a"
	groupsPath = "/v1/regions/test/projects/test/networking/security-groups"
	groupPath  = groupsPath + "/g1"
)

func createPeering(t *testing.T, f *busyFake, remote string, timeout time.Duration) resource.CreateResponse {
	t.Helper()
	return createPeeringWithMeta(t, remote, testClusterMeta(t, f.serve().URL, timeout))
}

func createPeeringWithMeta(t *testing.T, remote string, meta *Meta) resource.CreateResponse {
	t.Helper()
	r := withMeta(&vpcPeeringResource{}, meta)
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str("p1"), "vpc": str("near"), "region": str("test"), "project": str("test"),
		"remote_vpc": str(remote),
	})
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	return resp
}

// The race a configuration that binds and peers one VPC runs into. The
// binding and the peering both depend only on the cluster, so Terraform sends
// them in the same second.
// The binding moves the VPC to `updating`, and the peering is refused until it
// settles. The refusal wrote nothing, so the peering is sent again once the
// VPC reads `active`.
func TestAPeeringRefusedWhileItsVPCIsUpdatingIsSentAgainOnceItSettles(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 1
	f.reads[nearVPC] = []string{"updating", "updating", "active"}

	resp := createPeering(t, f, farVPC, time.Minute)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the peering failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
	}
	if got := f.sent(peerings); got != 2 {
		t.Errorf("the create was sent %d times, want 2: refused once, then taken", got)
	}
}

// The same 409 also means the direction is already peered, which no wait can
// change. With the VPC settled, the create is sent once more, in case the VPC
// settled between the refusal and the read, and a second refusal on a VPC
// still `active` is reported.
func TestAPeeringConflictOnASettledVPCIsReportedAfterOneResend(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 5
	f.reads[nearVPC] = []string{"active"}

	resp := createPeering(t, f, farVPC, time.Minute)
	assertConflictReported(t, resp.Diagnostics)
	if got := f.sent(peerings); got != 2 {
		t.Errorf("the create was sent %d times, want 2: once, then once more on a settled VPC", got)
	}
}

// The VPC was `updating` when the platform refused the peering and `active` a
// moment later, by the time the provider read it. Reporting the refusal then
// would lose a race the user has no part in, so the create is sent again.
func TestAPeeringRefusedJustBeforeItsVPCSettledIsSentAgain(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 1
	f.reads[nearVPC] = []string{"active"}

	resp := createPeering(t, f, farVPC, time.Minute)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the peering failed on a refusal its VPC had already moved past: %v", resp.Diagnostics.Errors())
	}
	if got := f.sent(peerings); got != 2 {
		t.Errorf("the create was sent %d times, want 2", got)
	}
}

// The same race on the binding, which is where it was first seen.
func TestABindingRefusedJustBeforeTheVPCSettledIsSentAgain(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[nearVPC] = 1
	f.reads[nearVPC] = []string{"active"}
	f.extra[nearVPC] = map[string]any{"securityGroups": []any{"g1"}, "uid": "00000000-0000-4000-8000-0000000000aa"}

	diags := attachToNear(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, f.serve().URL, time.Minute)))
	if diags.HasError() {
		t.Fatalf("the binding failed on a refusal its VPC had already moved past: %v", diags.Errors())
	}
	if got := f.sent(nearVPC); got != 2 {
		t.Errorf("the binding was sent %d times, want 2", got)
	}
}

// A VPC that failed doesn't settle into anything a peering can be declared on,
// so the refusal is reported rather than waited on.
func TestAPeeringConflictOnAFailedVPCIsReportedAtOnce(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 1
	f.reads[nearVPC] = []string{"failed"}

	resp := createPeering(t, f, farVPC, time.Minute)
	assertConflictReported(t, resp.Diagnostics)
	if got := f.sent(peerings); got != 1 {
		t.Errorf("the create was sent %d times, want 1", got)
	}
}

// The contract's other unsettled VPC is a remoteVpc in the same project.
func TestAPeeringWaitsForARemoteVPCInItsOwnProject(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 1
	f.reads[nearVPC] = []string{"active"}
	f.reads[sameVPC] = []string{"creating", "active"}

	resp := createPeering(t, f, sameVPC, time.Minute)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the peering failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
	}
	if got := f.sent(peerings); got != 2 {
		t.Errorf("the create was sent %d times, want 2", got)
	}
}

// A wait the timeout ends is reported with the platform's own refusal, so
// the reason and the request id still reach the user.
func TestAPeeringWaitThatRunsOutReportsTheRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newBusyFake(t)
		f.refusals[peerings] = 1
		f.reads[nearVPC] = []string{"updating"}
		client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			f.handle(recorder, req)
			return recorder.Result(), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		meta := &Meta{Client: client, Region: "test", Project: "test",
			Wait: waitConfig{Timeout: 50 * time.Millisecond, Interval: 10 * time.Millisecond}}
		resp := createPeeringWithMeta(t, farVPC, meta)
		assertConflictReported(t, resp.Diagnostics)
		if detail := resp.Diagnostics.Errors()[0].Detail(); !strings.Contains(detail, "timed out waiting") {
			t.Errorf("the error doesn't say the wait ran out:\n%s", detail)
		}
		if got := f.sent(peerings); got != 1 {
			t.Errorf("the create was sent %d times, want 1", got)
		}
		if !resp.State.Raw.IsNull() {
			t.Errorf("state was written for a create the platform refused: %v", resp.State.Raw)
		}
	})
}

func assertConflictReported(t *testing.T, diags diag.Diagnostics) {
	t.Helper()
	if !diags.HasError() {
		t.Fatal("the refusal was not reported")
	}
	if detail := diags.Errors()[0].Detail(); !strings.Contains(detail, "CONFLICT_IN_USE") {
		t.Errorf("the error doesn't carry the platform's reason:\n%s", detail)
	}
}

// setVPCSecurityGroups is refused while a binding change is still rendering,
// and the contract says to wait for the VPC to settle and retry.
func TestABindingRefusedWhileTheVPCIsUpdatingIsSentAgain(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[nearVPC] = 1
	f.reads[nearVPC] = []string{"updating", "updating", "active"}
	f.extra[nearVPC] = map[string]any{"securityGroups": []any{"g1"}, "uid": "00000000-0000-4000-8000-0000000000aa"}

	diags := attachToNear(t, withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, f.serve().URL, time.Minute)))
	if diags.HasError() {
		t.Fatalf("the binding failed on a refusal that waiting clears: %v", diags.Errors())
	}
	if got := f.sent(nearVPC); got != 2 {
		t.Errorf("the binding was sent %d times, want 2", got)
	}
}

// createSubnet is refused while its AddressPool isn't active.
func TestASubnetRefusedWhileItsAddressPoolIsCreatingIsSentAgain(t *testing.T) {
	for _, ref := range []string{poolPath, strings.Replace(poolPath, "/networking/", "/compute/", 1)} {
		t.Run(ref, func(t *testing.T) {
			f := newBusyFake(t)
			f.refusals[subnets] = 1
			f.reads[poolPath] = []string{"creating", "active"}

			r := withMeta(&subnetResource{}, testClusterMeta(t, f.serve().URL, time.Minute))
			raw, s := testValue(t, r, map[string]tftypes.Value{
				"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test"),
				"address_pool":  str(ref),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24),
			})
			resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("the subnet failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
			}
			if got := f.sent(subnets); got != 2 {
				t.Errorf("the create was sent %d times, want 2", got)
			}
		})
	}
}

func TestASubnetConflictDoesNotInventTheLookupToken(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[subnets] = 1
	f.reason[subnets] = "CONFLICT_DUPLICATE"
	f.reads[subnets+"/s1"] = []string{gone, "active"}
	f.extra[subnets+"/s1"] = map[string]any{"uid": identityHeld}

	r := withMeta(&subnetResource{}, testClusterMeta(t, f.serve().URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test"),
		"address_pool":  str(poolPath),
		"prefix_length": tftypes.NewValue(tftypes.Number, 24),
	})
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	assertRefusedWithAdopt(t, resp.Diagnostics, identityHeld)
	if got := f.sent(subnets); got != 1 {
		t.Errorf("sent %d creates, want the one that was refused", got)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("state was written for a subnet without this create's token: %v", resp.State.Raw)
	}
}

// updateSecurityGroup is refused while the group is still applying an earlier
// change, and the contract says to poll until it settles, then retry.
func TestASecurityGroupUpdateRefusedWhileItIsUpdatingIsSentAgain(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[groupPath] = 1
	f.reads[groupPath] = []string{"active", "active", "updating", "active"}
	f.extra[groupPath] = map[string]any{"uid": identityHeld, "rules": map[string]any{"ingress": []any{}, "egress": []any{}}, "ownerKind": "tenant"}

	r := withMeta(&securityGroupResource{}, testClusterMeta(t, f.serve().URL, time.Minute))
	base := map[string]tftypes.Value{"id": str("g1"), "region": str("test"), "project": str("test")}
	stateRaw, s := testValue(t, r, base)
	// A change to send: an update that changes nothing sends nothing.
	planRaw, _ := testValue(t, r, with(base, map[string]tftypes.Value{"display_name": str("renamed")}))
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: stateRaw, Schema: s.Schema}}
	setHeldUID(t, &resp.Private, identityHeld)
	r.Update(context.Background(), resource.UpdateRequest{Private: resp.Private,
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the update failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
	}
	if got := f.sent(groupPath); got != 2 {
		t.Errorf("the update was sent %d times, want 2", got)
	}
}

// busyConflictDecisions is the decision on every POST and PATCH whose 409 the
// contract says can mean something isn't settled, keyed by operation id.
var busyConflictDecisions = map[string]busyConflictDecision{
	"createVPCPeering": {
		says: "when a VPC you can already read is not settled `active`: the local VPC, or a " +
			"`remoteVpc` in your OWN project.",
		waits: true,
	},
	"setVPCSecurityGroups": {
		says: "a second change is refused rather than layered on a render that is running, so wait " +
			"for the VPC to settle and retry",
		waits: true,
	},
	"createSubnet": {
		says:  "the referenced AddressPool is not active",
		waits: true,
	},
	"updateSecurityGroup": {
		says: "the group is not in a state that accepts updates, because it is " +
			"`creating`, `updating` or `deleting`. Poll until it settles to `active` or `failed`, then retry.",
		waits: true,
	},
	"scaleCluster": {
		says: "Scale is admitted only from the settled `active` state",
		elsewhere: "the cluster resource sends its scale inside a wait that resends a 409 with no " +
			"reason, CONFLICT_STATE or CONFLICT_VERSION while the cluster reads `active`, `creating` or `updating` (scaleMayRetry)",
	},
	"scaleInstanceGroup": {
		says: "scale is admitted only from the settled `active` state",
		elsewhere: "the instance group resource resends a 409 with no reason, CONFLICT_IN_USE or " +
			"CONFLICT_STATE while the group reads `active`, `creating` or `updating` (scaleOnce)",
	},
	"upgradeCluster": {
		says: "Upgrade is admitted only from the settled `active` state",
		elsewhere: "the cluster resource waits for the cluster to settle before each upgrade step, and a " +
			"step refused while another run's operation has the cluster `creating` or `updating` waits for " +
			"it to finish and plans the step again (afterRefusedUpgrade). The same 409 without a reason " +
			"also answers a `failed` cluster, which no wait clears, so it reads the cluster rather than " +
			"going through busyRetry",
	},
	"createSecurityGroup": {
		says: "A group that is still tearing down (`state: deleting`) has not released its `id` and " +
			"produces the same conflict; retry once it is gone.",
		reasons: []string{"CONFLICT_DUPLICATE"},
		waits:   true,
	},
	"createCluster": {
		says: "Retrying without freeing capacity, asking for `admissible` or less, or raising the binding " +
			"limit returns the same result.",
		refused: "neither cause clears by waiting: a quota refusal needs capacity freed or a limit raised, " +
			"and the contract says a project being deleted leaves `deleting` only for a terminal state. " +
			"API v1.4 adds CONFLICT_STATE for an address pool that isn't `active` or a security group " +
			"being deleted, which conflictStateGuidance explains, and CONFLICT_VERSION for a lost race, " +
			"which the converging create sends again (retryOn)",
	},
	"createInstanceGroup": {
		says: "Retrying without freeing capacity, asking for `admissible` or less, or raising the binding " +
			"limit returns the same result.",
		refused: "neither cause clears by waiting: a duplicate id is a name in use, which the converging " +
			"create reads back, and a quota refusal needs capacity freed or a limit raised. API v1.4 adds " +
			"CONFLICT_STATE for an address pool that isn't `active`, which conflictStateGuidance explains, " +
			"and CONFLICT_VERSION for a lost race, which the converging create sends again (retryOn)",
	},
	"cancelCluster": {
		says: "Re-read the cluster and retry against its current operation.",
		elsewhere: "cluster_cancel.go reads the cluster after any refused cancel. A settled cluster has " +
			"nothing left to cancel, which is the opposite of busy, and an operation id that moved on is " +
			"cancelled once more by its new id",
	},
	"updateFileStore": {
		says: "the store is not in a state that accepts updates, because it is `creating`, `deleting` or " +
			"`failed`, a previous capacity change is still settling its quota accounting, or the reconcile " +
			"sweep is charging the store's quota; retry shortly.",
		reasons: []string{conflictInUse, conflictState},
		waits:   true,
	},
	"updateCluster": {
		says: "A `storage` raise on a cluster that is not `ACTIVE` answers this `409` without a reason; one " +
			"whose quota accounting is still settling or whose ceiling changed concurrently answers the same " +
			"and can be retried shortly. - A `nodePools` change on a cluster that is not `active`, or that " +
			"anything else changed before the change could start, answers this `409` without a reason; " +
			"re-read the cluster and retry.",
		elsewhere: "the cluster resource sends a storage raise as a PATCH of its own after the security groups " +
			"settle, and resends it after the cluster settles when it meets a 409 with no reason, " +
			"CONFLICT_STATE or CONFLICT_VERSION, at most maxStorageRaises times (raiseStorage). It sends a " +
			"`nodePools` change as a PATCH of its own too, and when its read before the PATCH shows an " +
			"operation still running it waits for the cluster to settle and compares the sets again " +
			"(poolMetadataEntriesOnceSettled). A cluster that changes between that read and the PATCH " +
			"still fails the apply with the 409, and the next apply reads it again",
	},
	"createFileStore": {
		says: "`details[].reason` is `CONFLICT_DUPLICATE` when a store with the supplied `id` already exists " +
			"in the project",
		refused: "no cause clears by waiting: the converging create reads a duplicate id back, capacity and " +
			"quota refusals need capacity freed or a limit raised, and a project being deleted only ends",
	},
	"updateNetwork": {
		says:    "is managed by the cluster lifecycle, so it cannot be modified via the tenant API.",
		refused: "a network a cluster provisioned stays read-only, which no wait changes",
	},
	"updateInstanceGroup": {
		says: "If the group is not in a settled state (it is `creating`, `updating` or `deleting`), poll " +
			"until it settles to `active`/`failed` and retry.",
		refused: "that cause answers a `securityGroups` change, and the instance group resource's update " +
			"sends only `displayName` and `description`. The causes it can meet, an immutable field or " +
			"a concurrent writer, don't clear by waiting",
	},
	"executeInstancePowerAction": {
		says: "a power action was already accepted against that server within the guard interval",
		refused: "the guard interval passing is the wait, and what clears it is another power action " +
			"being accepted, which a second send would be. A power action twice isn't the same as once, " +
			"so the power action reports the wait and leaves the resend to whoever invoked it",
	},
}

// busyConflictDecision is one operation's entry in busyConflictDecisions.
// Exactly one of waits, elsewhere and refused is set.
type busyConflictDecision struct {
	// says is the contract's own words for the unsettled cause, quoted from
	// the operation's 409 description with its line breaks folded to spaces.
	says string
	// waits says the 409 is waited out here, through a busyRetry.
	waits bool
	// reasons are the reasons a waited-out refusal can carry, CONFLICT_IN_USE
	// when empty.
	reasons []string
	// elsewhere names the code that already waits it out, and how.
	elsewhere string
	// refused says why a 409 the contract calls unsettled isn't waited out.
	refused string
}

// unsettled409 is how a 409 description says the operation can be refused
// while something isn't settled. It's deliberately broad: a match that isn't
// that case is decided once, with the words that show it.
var unsettled409 = regexp.MustCompile("(?i)settle|not active|`creating`|`updating`|retry|in.flight|" +
	"transient|tearing down|still being|clears|once it")

// The list of writes whose unsettled 409 is waited out is prose turned into
// code, as post503Decisions is. So every direction it could drift in fails
// here instead.
func TestEveryUnsettled409IsDecided(t *testing.T) {
	ops, _ := pinnedContract(t)
	for id, op := range ops {
		if op.method != http.MethodPost && op.method != http.MethodPatch {
			continue
		}
		says := op.own409 + " " + op.shared409
		if !unsettled409.MatchString(foldSpace.ReplaceAllString(says, " ")) {
			continue
		}
		if _, ok := busyConflictDecisions[id]; !ok {
			t.Errorf("%s %s (%s) has a 409 that can mean something isn't settled, and "+
				"busyConflictDecisions has no decision on it. Read its description, then decide it as "+
				"waited out, waited out elsewhere, or refused, with the words that decide it:\n%s",
				op.method, op.path, id, says)
		}
	}

	for id, d := range busyConflictDecisions {
		op, ok := ops[id]
		checkBusyConflictDecision(t, id, d, op, ok)
	}
	for id := range busyReasons {
		if _, ok := busyConflictDecisions[id]; !ok {
			t.Errorf("busyReasons waits out %s, which no decision covers", id)
		}
	}
}

// A repeated refusal waits longer before each resend, from the poll interval
// up to the cap, and every pause is jittered.
func TestARepeatedRefusalBacksOff(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 5
	f.reads[nearVPC] = []string{"updating", "active", "updating", "active", "updating", "active",
		"updating", "active", "updating", "active", "active"}
	meta := testClusterMeta(t, f.serve().URL, time.Minute)
	meta.Wait.Interval = time.Millisecond

	var paused []time.Duration
	busy := newBusyRetry("createVPCPeering", meta.Wait, vpcDependency(meta, clusterTarget{region: "test", project: "test"}, "near"))
	busy.backoffCap = 4 * time.Millisecond
	busy.jitter = func(d time.Duration) time.Duration { return d }
	busy.sleep = func(_ context.Context, d time.Duration) error {
		paused = append(paused, d)
		return nil
	}
	sends := 0
	err := busy.sendUntilSettled(context.Background(), func(ctx context.Context) (*http.Response, []byte, error) {
		sends++
		got, err := meta.Client.CreateVPCPeeringWithResponse(ctx, "test", "test", "near",
			k0rdent.VPCPeeringCreateRequest{Id: ptr("p1"), RemoteVpc: farVPC})
		if err != nil {
			return nil, nil, err
		}
		return got.HTTPResponse, got.Body, nil
	})
	if err != nil {
		t.Fatalf("the refusals were not waited out: %v", err)
	}
	if sends != 6 {
		t.Errorf("sent %d times, want 6: five refusals, then taken", sends)
	}
	want := []time.Duration{time.Millisecond, 2 * time.Millisecond, 4 * time.Millisecond, 4 * time.Millisecond}
	if !slices.Equal(paused, want) {
		t.Errorf("paused %v before the resends, want %v: none before the first, then doubling to the cap", paused, want)
	}
}

// A pause the deadline ends stops the resends, and says so.
func TestABackoffTheDeadlineEndsIsReported(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[peerings] = 2
	f.reads[nearVPC] = []string{"updating", "active", "updating"}
	meta := testClusterMeta(t, f.serve().URL, time.Minute)

	busy := newBusyRetry("createVPCPeering", meta.Wait, vpcDependency(meta, clusterTarget{region: "test", project: "test"}, "near"))
	busy.sleep = func(context.Context, time.Duration) error { return context.DeadlineExceeded }
	err := busy.sendUntilSettled(context.Background(), func(ctx context.Context) (*http.Response, []byte, error) {
		got, err := meta.Client.CreateVPCPeeringWithResponse(ctx, "test", "test", "near",
			k0rdent.VPCPeeringCreateRequest{Id: ptr("p1"), RemoteVpc: farVPC})
		if err != nil {
			return nil, nil, err
		}
		return got.HTTPResponse, got.Body, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
	if got := f.sent(peerings); got != 2 {
		t.Errorf("sent %d times, want 2", got)
	}
}

// Only an operation decided as waiting can build one, so a call site can't
// wait out a 409 nobody read the contract for.
func TestABusyRetryNeedsAWaitingDecision(t *testing.T) {
	for _, op := range []string{"updateNetwork", "scaleCluster", "createCluster"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s built a busyRetry", op)
				}
			}()
			newBusyRetry(op, waitConfig{})
		}()
	}
}

// A destroy hands the VPC back to its default group with the same call, so a
// VPC still rendering an earlier binding refuses it the same way.
func TestABindingDestroyWhileTheVPCIsUpdatingIsSentAgain(t *testing.T) {
	f := newBusyFake(t)
	f.refusals[nearVPC] = 1
	f.reads[nearVPC] = []string{"updating", "updating", "active"}
	f.extra[nearVPC] = map[string]any{"securityGroups": []any{"g1"}, "uid": identityHeld}

	r := withMeta(&vpcSecurityGroupsResource{}, testClusterMeta(t, f.serve().URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{
		"vpc": str("near"), "region": str("test"), "project": str("test"),
	})
	resp := resource.DeleteResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
	r.Delete(context.Background(), heldDelete(t, resp.State, identityHeld), &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the destroy failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
	}
	if got := f.sent(nearVPC); got != 2 {
		t.Errorf("the binding was sent %d times, want 2", got)
	}
}

// createSecurityGroup creates g1, whose name reads as each of these states in
// turn, and has the platform refuse that many creates of it as a duplicate.
func createSecurityGroup(t *testing.T, refusals int, reads ...string) (*busyFake, resource.CreateResponse) {
	t.Helper()
	f := newBusyFake(t)
	f.refusals[groupsPath] = refusals
	f.reason[groupsPath] = "CONFLICT_DUPLICATE"
	f.reads[groupPath] = reads
	f.extra[groupPath] = map[string]any{"uid": identityHeld, "rules": map[string]any{"ingress": []any{}, "egress": []any{}}}

	r := withMeta(&securityGroupResource{}, testClusterMeta(t, f.serve().URL, time.Minute))
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("g1"), "region": str("test"), "project": str("test")})
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	return f, resp
}

// A create that finds the old group still tearing down waits, and sends its one
// create once the name is free.
func TestASecurityGroupCreateWaitsBeforeItsFirstCreate(t *testing.T) {
	f, resp := createSecurityGroup(t, 0, "deleting", "deleting", "deleting", gone)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the create didn't wait for the name: %v", resp.Diagnostics.Errors())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.events); n < 2 || f.events[n-1] != "POST "+groupsPath || f.writes[groupsPath] != 1 {
		t.Errorf("want one create after the name read as missing, got %v", f.events)
	}
}

// A group still tearing down hasn't released its id, so a create under that
// id answers CONFLICT_DUPLICATE until it's gone. That's what a replacement
// with a configured id meets when another run is deleting the old group. Here
// the read before the create doesn't show the group yet.
func TestASecurityGroupCreateWaitsForTheOldOneToFinishDeleting(t *testing.T) {
	f, resp := createSecurityGroup(t, 1, gone, "deleting", "deleting", "deleting", gone)
	if resp.Diagnostics.HasError() {
		t.Fatalf("the create failed on a refusal that waiting clears: %v", resp.Diagnostics.Errors())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	missing := "404 " + groupPath
	write := "POST " + groupsPath
	n := len(f.events)
	if n < 4 || f.events[0] != missing || f.events[1] != write || f.events[n-1] != write || slices.ContainsFunc(f.events[2:n-1], func(event string) bool { return event != missing }) {
		t.Errorf("want two creates separated by missing reads, got %v", f.events)
	}
}

// A delete that ends without deleting leaves the name in use: before the first
// create nothing is sent, and after a refused one no second create.
func TestASecurityGroupCreateStopsIfTheDeletingGroupBecomesActive(t *testing.T) {
	for name, tc := range map[string]struct {
		reads []string
		sent  int
	}{
		"found by the first read":   {[]string{"deleting", "deleting", "active"}, 0},
		"found by a refused create": {[]string{gone, "deleting", "deleting", "active"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f, resp := createSecurityGroup(t, 1, tc.reads...)
			assertRefusedWithAdopt(t, resp.Diagnostics, identityHeld)
			if got := f.sent(groupsPath); got != tc.sent {
				t.Errorf("sent %d creates for an occupied name, want %d", got, tc.sent)
			}
		})
	}
}

// The same CONFLICT_DUPLICATE on a group that isn't going anywhere is a
// name in use, and stays a refusal with the `adopt_uid` line.
func TestASecurityGroupCreateOnALiveDuplicateIsRefused(t *testing.T) {
	f, resp := createSecurityGroup(t, 1, gone, "active")
	assertRefusedWithAdopt(t, resp.Diagnostics, identityHeld)
	if got := f.sent(groupsPath); got != 1 {
		t.Errorf("the create was sent %d times, want 1", got)
	}
}

func checkBusyConflictDecision(t *testing.T, id string, d busyConflictDecision, op contractOperation, ok bool) {
	t.Helper()
	switch {
	case !ok:
		t.Errorf("busyConflictDecisions decides %s, which the contract no longer has", id)
		return
	case op.method != http.MethodPost && op.method != http.MethodPatch:
		t.Errorf("busyConflictDecisions decides %s, which is a %s", id, op.method)
	case !strings.Contains(foldSpace.ReplaceAllString(op.own409, " "), d.says):
		t.Errorf("%s's 409 no longer says %q, which is what its decision stands on. It says:\n%s",
			id, d.says, op.own409)
	}
	set := 0
	for _, on := range []bool{d.waits, d.elsewhere != "", d.refused != ""} {
		if on {
			set++
		}
	}
	if set != 1 {
		t.Errorf("%s: a decision waits, names where it's waited out, or says why it isn't, "+
			"and this one does %d of those", id, set)
	}
	want := d.reasons
	if len(want) == 0 {
		want = []string{conflictInUse}
	}
	if got, ok := busyReasons[id]; ok != d.waits || (ok && !slices.Equal(got, want)) {
		t.Errorf("%s is decided as waiting %v on %v, and busyReasons has %v", id, d.waits, want, got)
	}
}
