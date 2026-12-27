package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const resumeVPCUID = "00000000-0000-4000-8000-00000000000b"

// A refresh can see a VPC while the instance group is still creating.
// The SDK selects the lowest visible ID each time it lists the group's VPCs.
func TestInstanceGroupResumeVPC(t *testing.T) {
	for _, tc := range []struct {
		name   string
		active []string
		want   string
	}{
		{"unchanged", []string{"vpc-z"}, "vpc-z"},
		{"lower_id_appears", []string{"vpc-z", "vpc-a"}, "vpc-a"},
		{"empty_at_settlement", []string{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkGroupResumeVPC(t, tc.active, tc.want)
		})
	}
}

type resumeVPCLists struct {
	pending, active atomic.Int32
}

func checkGroupResumeVPC(t *testing.T, active []string, want string) {
	t.Helper()
	var lists resumeVPCLists
	platform, run := lists.fixture(t, active)
	first := interruptVPCGroupCreate(t, platform, run)
	before := lists.pending.Load()
	refreshed, proof := run.read(first.state, first.private)
	if lists.pending.Load() <= before || lists.active.Load() != 0 || !r3Marker(t, proof) {
		t.Fatal("refresh didn't observe the pending group's VPCs with the create still unsettled")
	}
	resumeVPCCheck(t, refreshed, proof, "creating", "vpc-z")
	plan := resumeVPCPlan(t, run, refreshed, proof)

	// The plan has already crossed the protocol boundary when visibility changes.
	platform.settle()
	result := run.apply(t.Context(), refreshed, plan)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 {
		t.Fatalf("resume failed: %v", errs)
	}
	if lists.active.Load() == 0 || r3Marker(t, result.private) {
		t.Fatal("resume didn't list the active group's VPCs and clear the unsettled marker")
	}
	resumeVPCCheck(t, result.state, result.private, "active", want)
	conforms(t, plan.state, result.state)
	settled, private := run.read(result.state, result.private)
	resumeVPCCheck(t, settled, private, "active", want)
	checkGroupConvergence(t, run, settled, private)
	checkStoppedCreateWrites(t, platform)
}

func (lists *resumeVPCLists) fixture(t *testing.T, active []string) (*slowPlatform, *protocolRun) {
	t.Helper()
	const kind = "instance group"
	platform := hardwarePlatform(t, kind)
	platform.setField("uid", resumeVPCUID)
	upstream := platform.handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/elsewhere/networking/vpcs" {
			upstream.ServeHTTP(w, r)
			return
		}
		if r.URL.Query().Get("instanceGroupId") != resumeVPCUID {
			t.Error("VPC lookup didn't filter by the original instance group UID")
		}
		ids := []string{"vpc-z"}
		if platformState(platform) == "active" {
			lists.active.Add(1)
			ids = active
		} else {
			lists.pending.Add(1)
		}
		rows := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			rows = append(rows, map[string]any{"id": id, "state": "active", "ownerKind": "instance_group", "ownerId": resumeVPCUID})
		}
		writeJSON(w, map[string]any{"vpcs": rows, "totalCount": len(rows)})
	}))
	t.Cleanup(server.Close)
	fixture := pendingKinds()[kind]
	run := newProtocolRun(t, server.URL, instanceGroupResourceSuffix, fixture.plan(t, fixture.build(&Meta{})), map[string]string{"create": "5s"})
	return platform, run
}

func interruptVPCGroupCreate(t *testing.T, platform *slowPlatform, run *protocolRun) applied {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	create := run.plan(null, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	platform.mu.Lock()
	platform.interrupt = cancel
	platform.mu.Unlock()
	first := run.apply(ctx, null, create)
	if ctx.Err() != context.Canceled || len(diagnosticErrors(first.diags)) != 0 || first.state.IsNull() {
		t.Fatalf("expected an interrupted create kept untainted with a retained state row: %v", diagnosticErrors(first.diags))
	}
	if protocolPrivateUID(t, first.private) != resumeVPCUID || !r3Marker(t, first.private) {
		t.Fatal("interrupted create lost the UID or unsettled marker")
	}
	return first
}

func resumeVPCPlan(t *testing.T, run *protocolRun, refreshed tftypes.Value, proof []byte) protoPlan {
	t.Helper()
	plan := run.plan(refreshed, proof)
	if len(plan.replace) != 0 || stateOf(t, plan.state) != "(known after apply)" {
		t.Fatal("expected an in-place resume")
	}
	var attrs map[string]tftypes.Value
	if err := plan.state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if v, ok := attrs["vpc"]; !ok || v.IsKnown() {
		t.Error("the resume plan must leave vpc unknown even after refresh found vpc-z")
	}
	return plan
}

func resumeVPCCheck(t *testing.T, state tftypes.Value, private []byte, phase, want string) {
	t.Helper()
	if state.IsNull() || stateOf(t, state) != phase {
		t.Fatalf("expected a %s group", phase)
	}
	resumeBindingIdentity(t, state, private, resumeVPCUID)
	got := ownedVPCFromState(t, state)
	if want == "" {
		if got != nil {
			t.Fatalf("expected null vpc, got %q", *got)
		}
	} else if got == nil || *got != want {
		t.Fatalf("the %s group didn't report %q", phase, want)
	}
}
