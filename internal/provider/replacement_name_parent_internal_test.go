package provider

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const replacementNetworking = "/v1/regions/test/projects/test/networking/"
const replacementEndpoint = "http://127.0.0.1"

type parentReplacementFixture struct {
	run         *protocolRun
	provider    inProcessGroupProvider
	prior       tftypes.Value
	status      int
	state       string
	deletes     int
	parentReads int
}

func TestReplacementChecksParentBeforeDelete(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{subnetResourceSuffix, vpcPeeringResourceSuffix} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusInternalServerError, http.StatusOK} {
				t.Run(strconv.Itoa(status), func(t *testing.T) {
					t.Parallel()
					checkReplacementParent(t, kind, status)
				})
			}
		})
	}
}

func checkReplacementParent(t *testing.T, kind string, status int) {
	t.Helper()
	fixture := newParentReplacementFixture(t, kind)
	plan, warnings := fixture.plan(t)
	if strings.Contains(warnings, "Destination ") {
		t.Errorf("the parent was present during plan: %s", warnings)
	}
	fixture.status, fixture.state = status, stateDeleting
	errs := fixture.checkDeleteRefused(t, plan)
	if status == http.StatusNotFound || status == http.StatusOK {
		problem := "does not exist"
		if status == http.StatusOK {
			problem = "is being deleted"
		}
		containsAll(t, "delete refusal", errs, "Destination", "new-parent", problem, "apply again")
	} else {
		containsAll(t, "delete refusal", errs, "Could not check whether", strconv.Itoa(status))
	}
}

func newParentReplacementFixture(t *testing.T, kind string) *parentReplacementFixture {
	t.Helper()
	parent, collection, children := "vpc", "vpcs", "peerings"
	config := map[string]tftypes.Value{
		"id": str("child"), nameRemoteVPC: tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
	}
	if kind == subnetResourceSuffix {
		parent, collection, children = nameNetwork, "networks", "subnets"
		config = map[string]tftypes.Value{
			"id": str("child"), nameAddressPool: tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			namePrefixLength: num(24), allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true),
		}
	}
	config[parent] = str("new-parent")
	parentPath := replacementNetworking + collection + "/new-parent"
	oldPath := replacementNetworking + collection + "/old-parent/" + children + "/child"
	fixture := &parentReplacementFixture{status: http.StatusOK, state: settledState}
	fake := newBusyFake(t)
	fake.reads[oldPath] = []string{settledState}
	fake.extra[oldPath] = map[string]any{"uid": identityHeld, "network": "old-parent"}
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == oldPath:
			fixture.deletes++
			fake.reads[oldPath] = nil
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && r.URL.Path == parentPath:
			fixture.parentReads++
			if fixture.status != http.StatusOK {
				writeTestError(t, w, fixture.status, http.StatusText(fixture.status))
				return
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{
				"id": "new-parent", "type": "evpn", "state": fixture.state,
				"evpn": map[string]any{"type": "l3vpn"},
			})
		default:
			fake.handle(w, r)
		}
	})
	meta := &Meta{Client: testHandlerClient(t, api), Endpoint: replacementEndpoint, Region: "test", Project: "test",
		Wait: waitConfig{Interval: time.Millisecond, Timeout: time.Second}}
	fixture.provider = inProcessGroupProvider{aiProvider: &aiProvider{}, meta: meta}
	run := newProtocolRunWithProvider(t, replacementEndpoint, kind, config, nil, fixture.provider)
	raw := `{"id":"child","uid":"` + identityHeld + `","state":"active","region":"test","project":"test","` + parent + `":"old-parent"}`
	prior, diags := upgradeThroughProtocol(t, run.ps, run.typeName, stateHistories[kind].version(), []byte(raw))
	if errs := diagnosticErrors(diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	fixture.run, fixture.prior = run, prior
	return fixture
}

func (f *parentReplacementFixture) plan(t *testing.T) (protoPlan, string) {
	t.Helper()
	core := ownershipCore{t: t}
	var planned coreRun
	next, ok := core.plan(f.run, &coreRow{value: f.prior}, &planned)
	if !ok || next.action != coreReplace {
		t.Fatalf("expected a replacement plan, got action %v and errors %v", next.action, planned.planErrs)
	}
	return next.plan, strings.Join(planned.planWarns, "\n")
}

func (f *parentReplacementFixture) checkDeleteRefused(t *testing.T, plan protoPlan) string {
	t.Helper()
	done := f.run.destroy(f.prior, plan.private)
	errs := strings.Join(diagnosticErrors(done.diags), "\n")
	containsAll(t, "delete refusal", strings.ToLower(errs), "nothing was sent", "row stays in state")
	if f.deletes != 0 || !done.state.Equal(f.prior) {
		t.Errorf("sent %d DELETE requests, state kept: %t", f.deletes, done.state.Equal(f.prior))
	}
	return errs
}

func TestReplacementAllowsOnlyThePlannedDestinationNetwork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, network, project string
		replace                bool
	}{
		{name: "new", network: "new-parent"},
		{name: "same-ID replacement", network: "new-parent", replace: true},
		{name: "different network", network: "other-network"},
		{name: "different project", network: "new-parent", project: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newParentReplacementFixture(t, subnetResourceSuffix)
			config := map[string]tftypes.Value{
				"id": str(tc.network), allowReplaceAttribute: tftypes.NewValue(tftypes.Bool, true),
				"evpn": nestedValue(t, &networkResource{}, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
			}
			if tc.project != "" {
				config[nameProject] = str(tc.project)
			}
			run := newProtocolRunWithProvider(t, replacementEndpoint, networkResourceSuffix, config, nil, f.provider)
			f.status = http.StatusNotFound
			var row *coreRow
			if tc.replace {
				raw := `{"id":"new-parent","uid":"00000000-0000-4000-8000-00000000aaaa","state":"active","region":"test","project":"test","type":"evpn"}`
				prior, diags := upgradeThroughProtocol(t, run.ps, run.typeName, stateHistories[networkResourceSuffix].version(), []byte(raw))
				if errs := diagnosticErrors(diags); len(errs) != 0 {
					t.Fatal(errs)
				}
				row = &coreRow{value: prior}
			}
			core := ownershipCore{t: t, force: tc.replace}
			var planned coreRun
			if _, ok := core.plan(run, row, &planned); !ok {
				t.Fatalf("network plan failed: %v", planned.planErrs)
			}
			plan, warnings := f.plan(t)
			f.run.configure() // Apply uses the mark from the plan.
			if tc.network != "new-parent" || tc.project != "" {
				containsAll(t, "plan warning", warnings, "Destination network not found", "new-parent")
				f.checkDeleteRefused(t, plan)
				return
			}
			if strings.Contains(warnings, "Destination network not found") {
				t.Errorf("the plan creates the network: %s", warnings)
			}
			done := f.run.destroy(f.prior, plan.private)
			if errs := diagnosticErrors(done.diags); len(errs) != 0 || f.deletes != 1 || !done.state.IsNull() {
				t.Errorf("the planned network should allow deletion, got %d DELETE requests, state dropped: %t, errors: %v",
					f.deletes, done.state.IsNull(), errs)
			}
		})
	}
}

// The plan creates the network, so a subnet's replacement doesn't need to find it.
// It still doesn't delete the subnet in an outage of the network's reads.
func TestReplacementKeepsSubnetWhenItsNewNetworkCannotBeReached(t *testing.T) {
	t.Parallel()
	f := newParentReplacementFixture(t, subnetResourceSuffix)
	f.status = http.StatusNotFound
	network := newProtocolRunWithProvider(t, replacementEndpoint, networkResourceSuffix, map[string]tftypes.Value{
		"id":   str("new-parent"),
		"evpn": nestedValue(t, &networkResource{}, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
	}, nil, f.provider)
	network.plan(tftypes.NewValue(network.obj, nil), nil)
	plan, _ := f.plan(t)
	f.run.configure()
	f.status = http.StatusBadGateway
	containsAll(t, "delete refusal", f.checkDeleteRefused(t, plan), "Could not check whether the subnet can be replaced", "502", "apply again")
	f.status = http.StatusNotFound
	done := f.run.destroy(f.prior, plan.private)
	if errs := diagnosticErrors(done.diags); len(errs) != 0 || f.deletes != 1 || !done.state.IsNull() {
		t.Errorf("after the outage: %d DELETEs, state dropped %t, errors %v", f.deletes, done.state.IsNull(), errs)
	}
}

func TestRemoteVPCReadInAnOutageIsAnError(t *testing.T) {
	t.Parallel()
	for status, fails := range map[int]bool{
		http.StatusForbidden: false, http.StatusInternalServerError: true, http.StatusBadGateway: true, http.StatusServiceUnavailable: true,
	} {
		meta := &Meta{Client: testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			writeTestError(t, w, status, http.StatusText(status))
		}))}
		why, err := readMissingVPC(t.Context(), meta, clusterTarget{region: "test", project: "test"}, "remote")
		if !why.none() || (err != nil) != fails || fails && !unserved(err) {
			t.Errorf("%d: refusal %+v, error %v, want an error %t", status, why, err, fails)
		}
	}
}

func TestReplacementPendingVPCOwnerOnlySuppressesWarning(t *testing.T) {
	t.Parallel()
	f := newParentReplacementFixture(t, vpcPeeringResourceSuffix)
	f.status = http.StatusNotFound
	_, warnings := f.plan(t)
	containsAll(t, "plan without the owner", warnings, "Destination VPC not found", "new-parent")
	owner := newProtocolRunWithProvider(t, replacementEndpoint, instanceGroupResourceSuffix, opsGroup(settledState), nil, f.provider)
	owner.plan(tftypes.NewValue(owner.obj, nil), nil)
	plan, warnings := f.plan(t)
	if strings.Contains(warnings, "Destination VPC not found") {
		t.Errorf("the plan creates a VPC owner in this scope: %s", warnings)
	}
	errs := f.checkDeleteRefused(t, plan)
	containsAll(t, "delete refusal with pending owner", errs, "Destination VPC not found", "new-parent")
}

func TestReplacementWithUnknownVPCDoesNotCheckParent(t *testing.T) {
	t.Parallel()
	f := newParentReplacementFixture(t, vpcPeeringResourceSuffix)
	f.run.config = withValues(t, f.run.config, map[string]tftypes.Value{"vpc": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)})
	plan, warnings := f.plan(t)
	if strings.Contains(warnings, "Destination VPC not found") {
		t.Errorf("the VPC ID is unknown: %s", warnings)
	}
	done := f.run.destroy(f.prior, plan.private)
	if errs := diagnosticErrors(done.diags); len(errs) != 0 || f.deletes != 1 || !done.state.IsNull() || f.parentReads != 0 {
		t.Errorf("unknown VPC: %d parent reads, %d DELETE requests, state dropped: %t, errors: %v",
			f.parentReads, f.deletes, done.state.IsNull(), errs)
	}
}

func TestReplacementMarkClearedForPlainDestroy(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{subnetResourceSuffix, vpcPeeringResourceSuffix} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newParentReplacementFixture(t, kind)
			f.status = http.StatusNotFound
			plan, warnings := f.plan(t)
			containsAll(t, "replacement plan", warnings, "not found", "new-parent")
			row := &coreRow{value: f.prior, private: plan.private}
			reads := f.parentReads
			deletePlan := f.run.planDelete(row)
			done := f.run.destroy(row.value, deletePlan.private)
			if errs := diagnosticErrors(done.diags); len(errs) != 0 || f.deletes != 1 || !done.state.IsNull() || f.parentReads != reads {
				t.Errorf("plain destroy: %d parent reads, %d DELETE requests, state dropped: %t, errors: %v",
					f.parentReads-reads, f.deletes, done.state.IsNull(), errs)
			}
		})
	}
}
