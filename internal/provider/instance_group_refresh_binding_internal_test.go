package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	refreshGroupType    = "/v1/regions/test/compute/cluster-types/test"
	refreshGroupVersion = refreshGroupType + "/versions/1f2e3d4e-a5b6-7c8d-9e0f-a1b2c3d4e5f6"
)

func TestInstanceGroupRefreshBinding(t *testing.T) {
	for _, phase := range []string{"before_resume", "after_settlement"} {
		for _, reply := range []string{"complete", "omitted_clusterType"} {
			t.Run(phase+"/"+reply, func(t *testing.T) {
				checkGroupRefreshBinding(t, phase == "before_resume", reply == "omitted_clusterType")
			})
		}
	}
}

func checkGroupRefreshBinding(t *testing.T, pending, omit bool) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, "instance group", nil)
	t.Cleanup(func() { checkStoppedCreateWrites(t, platform) })
	platform.setField("clusterType", refreshGroupVersion)
	first := interruptedGroupCreate(t, platform, run)
	uid := first.uid
	// Establish both the configured reference and the version returned for it.
	prior, private := run.read(first.state, first.private)
	requireGroupRefreshBinding(t, prior, private, uid, true)
	if !pending {
		prior, private = settleRefreshGroup(t, platform, run, prior, private)
		requireGroupRefreshBinding(t, prior, private, uid, false)
	}

	resp := readGroupBinding(t, platform, run, uid, prior, private, omit)
	// Inspect the returned row even on error. Another GET could hide a lost binding.
	state := run.value(resp.NewState)
	requireGroupRefreshBinding(t, state, resp.Private, uid, pending)
	if pending {
		state, private = settleRefreshGroup(t, platform, run, state, resp.Private)
		requireGroupRefreshBinding(t, state, private, uid, false)
	} else {
		private = resp.Private
	}
	next := run.plan(state, private)
	if len(next.replace) != 0 || !next.state.Equal(state) {
		t.Error("the confirmed group didn't produce an empty plan")
	}
}

func readGroupBinding(t *testing.T, platform *slowPlatform, run *protocolRun, uid string, prior tftypes.Value, private []byte, omit bool) *tfprotov6.ReadResourceResponse {
	t.Helper()
	// Change only the ordinary refresh GET. The wait and its readback stay intact.
	var observed atomic.Bool
	platform.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+platform.id) {
			return
		}
		if body["uid"] != uid || body["clusterType"] != refreshGroupVersion {
			t.Error("the refresh fixture lost the original group or version")
		}
		if omit {
			delete(body, "clusterType")
		}
		observed.Store(true)
	})
	resp, err := run.ps.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{
		TypeName: run.typeName, CurrentState: run.dynamic(prior), Private: private,
	})
	platform.setAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !observed.Load() {
		t.Fatal("refresh didn't read the instance group")
	}
	text := strings.ToLower(strings.Join(diagnosticErrors(resp.Diagnostics), " "))
	if omit {
		if !strings.Contains(text, "clustertype") && !strings.Contains(text, "cluster_type") && !strings.Contains(text, "cluster type") {
			t.Errorf("refresh didn't diagnose the missing clusterType, got %q", text)
		}
	} else if len(resp.Diagnostics) != 0 {
		t.Fatalf("complete refresh returned diagnostics: %s", text)
	}
	return resp
}

func requireGroupRefreshBinding(t *testing.T, state tftypes.Value, private []byte, uid string, pending bool) {
	t.Helper()
	if state.IsNull() {
		t.Fatal("lost the group during refresh or recovery")
	}
	if protocolPrivateUID(t, private) != uid || r3Marker(t, private) != pending {
		t.Error("the private UID or unfinished create marker changed unexpectedly")
	}
	phase := "active"
	if pending {
		phase = creatingState
	}
	for key, want := range map[string]string{
		"id": "g1", "uid": uid, "state": phase, "cluster_type": refreshGroupType, "cluster_type_resolved": refreshGroupVersion,
	} {
		if got := recoveryValue(t, state, key); !got.Equal(str(want)) {
			t.Errorf("%s = %s, want %q", key, got, want)
		}
	}
}

func settleRefreshGroup(t *testing.T, p *slowPlatform, run *protocolRun, state tftypes.Value, private []byte) (tftypes.Value, []byte) {
	t.Helper()
	plan := run.plan(state, private)
	if len(plan.replace) != 0 || !onlyResume(plan.state, state) || recoveryValue(t, plan.state, nameState).IsKnown() {
		t.Fatal("expected an in-place wait without replacement")
	}
	p.settle()
	result := run.apply(t.Context(), state, plan)
	if errs := diagnosticErrors(result.diags); len(errs) != 0 {
		t.Fatalf("resume failed: %v", errs)
	}
	conforms(t, plan.state, result.state)
	return result.state, result.private
}
