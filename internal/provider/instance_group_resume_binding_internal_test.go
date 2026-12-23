package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	resumeBindingAttr = "cluster_type_resolved"
	resumeBindingBase = "/v1/regions/test/compute/cluster-types/test/versions/"
	resumeBindingURI  = resumeBindingBase + "1f2e3d4e-a5b6-7c8d-9e0f-a1b2c3d4e5f6"
)

type resumeBindingCase struct {
	name                   string
	settled                string
	omitPrior, skipRefresh bool
}

func TestInstanceGroupResumeResolvedType(t *testing.T) {
	const changed = resumeBindingBase + "2f2e3d4e-a5b6-7c8d-9e0f-a1b2c3d4e5f6"
	for _, tc := range []resumeBindingCase{
		{name: "stable", settled: resumeBindingURI},
		{name: "omitted prior", omitPrior: true, settled: resumeBindingURI},
		{name: "changed version", settled: changed},
		{name: "equivalent absolute URI", settled: "https://api.example.invalid" + resumeBindingURI},
		{name: "missing final URI"},
		{name: "missing prior and final URI", omitPrior: true},
		{name: "skip refresh/stable", skipRefresh: true, settled: resumeBindingURI},
		{name: "skip refresh/changed version", skipRefresh: true, settled: changed},
		{name: "skip refresh/missing final URI", skipRefresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkResumeBinding(t, tc) })
	}
}

type interruptedGroup struct {
	applied
	uid string
}

func startGroupResume(t *testing.T) (*slowPlatform, *protocolRun, interruptedGroup) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, "instance group", nil)
	platform.setField("clusterType", resumeBindingURI)
	first := interruptedGroupCreate(t, platform, run)
	if first.uid == networkRecoveryTestNewUID {
		t.Fatal("expected a distinct original private UID")
	}
	t.Cleanup(func() { checkStoppedCreateWrites(t, platform) })
	return platform, run, first
}

func interruptedGroupCreate(t *testing.T, platform *slowPlatform, run *protocolRun) interruptedGroup {
	t.Helper()
	first := interruptedCreate(run, platform)
	if first.state.IsNull() || !keptInterrupt(first.diags) || !r3Marker(t, first.private) {
		t.Fatalf("expected an interrupted create kept untainted, got %v", diagnosticErrors(first.diags))
	}
	uid := protocolPrivateUID(t, first.private)
	if uid == "" {
		t.Fatal("the interrupted create saved no private UID")
	}
	return interruptedGroup{applied: first, uid: uid}
}

func checkGroupConvergence(t *testing.T, run *protocolRun, refreshed tftypes.Value, proof []byte) {
	t.Helper()
	if next := run.plan(refreshed, proof); len(next.replace) != 0 || !next.state.Equal(refreshed) {
		t.Fatal("the settled group didn't converge to an empty plan")
	}
}

// The first active GET completes the wait. Only subsequent reads see the change.
func confirmGroupResume(t *testing.T, platform *slowPlatform, run *protocolRun, prior tftypes.Value, plan protoPlan, change func(map[string]any)) applied {
	t.Helper()
	uid := protocolPrivateUID(t, plan.private)
	var reads atomic.Int32
	platform.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+platform.id) || body["state"] != "active" {
			return
		}
		if body["uid"] != uid || body["clusterType"] != resumeBindingURI {
			t.Error("unexpected group identity before the final read")
		}
		if reads.Add(1) > 1 {
			change(body)
		}
	})
	platform.settle()
	result := run.apply(t.Context(), prior, plan)
	if reads.Load() < 2 {
		t.Fatal("the apply didn't reach the final group read")
	}
	resumeBindingIdentity(t, result.state, result.private, uid)
	return result
}

func checkResumeBinding(t *testing.T, tc resumeBindingCase) {
	t.Helper()
	platform, run, first := startGroupResume(t)
	uid := first.uid
	prior, private := resumeBindingPrior(t, platform, run, first, tc)
	plan := groupWaitPlan(t, run, prior, private, !tc.omitPrior)
	result := confirmGroupResume(t, platform, run, prior, plan, func(body map[string]any) {
		if tc.settled == "" {
			delete(body, "clusterType")
		} else {
			body["clusterType"] = tc.settled
		}
	})
	want := tc.settled
	if want == "" {
		result = resumeBindingRetry(t, platform, run, prior, result, uid)
		want = resumeBindingURI
	} else {
		resumeBindingSettlement(t, prior, result, tc.settled)
		if tc.settled == resumeBindingURI {
			conforms(t, plan.state, result.state)
		}
	}
	refreshed, proof := run.read(result.state, result.private)
	resumeBindingIdentity(t, refreshed, proof, uid)
	if r3Marker(t, proof) || stateOf(t, refreshed) != "active" || !recoveryValue(t, refreshed, resumeBindingAttr).Equal(str(want)) {
		t.Fatal("refresh lost the confirmed binding or revived the unfinished create")
	}
	checkGroupConvergence(t, run, refreshed, proof)
}

func resumeBindingPrior(t *testing.T, platform *slowPlatform, run *protocolRun, first interruptedGroup, tc resumeBindingCase) (tftypes.Value, []byte) {
	t.Helper()
	prior, private := run.read(first.state, first.private)
	if tc.skipRefresh {
		// A second interruption saves the refreshed URI. Plan directly from that row.
		stopped := interruptedApply(run, platform, prior, run.plan(prior, private))
		if len(diagnosticErrors(stopped.diags)) == 0 || stopped.state.IsNull() {
			t.Fatal("expected another interrupted wait with a retained row")
		}
		prior, private = stopped.state, stopped.private
	}
	checkPendingGroup(t, prior, private, first.uid, str(first.uid))
	if tc.omitPrior {
		prior = withValues(t, prior, map[string]tftypes.Value{resumeBindingAttr: tftypes.NewValue(tftypes.String, nil)})
	}
	return prior, private
}

func resumeBindingIdentity(t *testing.T, state tftypes.Value, private []byte, uid string) {
	t.Helper()
	if state.IsNull() || !recoveryValue(t, state, "uid").Equal(str(uid)) || protocolPrivateUID(t, private) != uid {
		t.Fatal("the public and private UIDs must match the original group")
	}
}

func resumeBindingRetry(t *testing.T, platform *slowPlatform, run *protocolRun, prior tftypes.Value, result applied, uid string) applied {
	t.Helper()
	errs := diagnosticErrors(result.diags)
	detail := strings.ToLower(strings.Join(errs, " "))
	if len(errs) == 0 {
		t.Error("settlement succeeded without the required clusterType")
	} else if !strings.Contains(detail, "clustertype") && !strings.Contains(detail, "cluster_type") && !strings.Contains(detail, "cluster type") {
		t.Errorf("the error didn't identify the missing cluster type: %v", errs)
	}
	for _, name := range []string{"cluster_type", resumeBindingAttr} {
		if !recoveryValue(t, result.state, name).Equal(recoveryValue(t, prior, name)) {
			t.Errorf("the incomplete read changed %s", name)
		}
	}
	if !r3Marker(t, result.private) {
		t.Fatal("the incomplete read cleared the unfinished create")
	}
	// Restore the required field and retry without a refresh that could hide a lost binding.
	platform.setAnswer(nil)
	retry := groupWaitPlan(t, run, result.state, result.private, !recoveryValue(t, prior, resumeBindingAttr).IsNull())
	got := run.apply(t.Context(), result.state, retry)
	resumeBindingIdentity(t, got.state, got.private, uid)
	resumeBindingSettlement(t, prior, got, resumeBindingURI)
	conforms(t, retry.state, got.state)
	return got
}

func groupWaitPlan(t *testing.T, run *protocolRun, prior tftypes.Value, private []byte, known bool) protoPlan {
	t.Helper()
	plan := groupResumePlan(t, run, prior, private)
	if !onlyResume(plan.state, prior) {
		t.Fatal("expected a wait without edits")
	}
	groupResumePlanBinding(t, plan, known)
	return plan
}

func resumeBindingSettlement(t *testing.T, prior tftypes.Value, result applied, settled string) {
	t.Helper()
	errs := diagnosticErrors(result.diags)
	// Terraform compares the exact planned string even when both URIs identify the same version.
	if settled != resumeBindingURI {
		containsAll(t, "settlement error", strings.Join(errs, "\n"), resumeBindingAttr)
	} else if len(errs) != 0 {
		t.Fatal(errs)
	}
	if result.state.IsNull() || !recoveryValue(t, result.state, "uid").Equal(recoveryValue(t, prior, "uid")) {
		t.Fatal("settlement lost the refreshed group")
	}
	if stateOf(t, result.state) != "active" || r3Marker(t, result.private) {
		t.Fatal("the confirmed group still needs a create wait")
	}
	if got := recoveryValue(t, result.state, resumeBindingAttr); !got.Equal(str(settled)) {
		t.Errorf("saved %s, want the confirmed URI %s", got, settled)
	}
}
