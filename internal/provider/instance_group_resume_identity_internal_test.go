package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func checkPendingGroup(t *testing.T, prior tftypes.Value, private []byte, uid string, publicUID tftypes.Value) {
	t.Helper()
	if prior.IsNull() || stateOf(t, prior) != creatingState || !r3Marker(t, private) || protocolPrivateUID(t, private) != uid {
		t.Fatal("refresh lost the pending group or its private identity")
	}
	if !recoveryValue(t, prior, "uid").Equal(publicUID) {
		t.Fatalf("expected public UID %s after refresh", publicUID)
	}
	if got := recoveryValue(t, prior, resumeBindingAttr); !got.Equal(str(resumeBindingURI)) {
		t.Fatalf("prior URI = %s, want %s", got, resumeBindingURI)
	}
}

func groupResumeUIDPlan(t *testing.T, run *protocolRun, state tftypes.Value, private []byte, uid string, missing bool) protoPlan {
	t.Helper()
	publicUID := str(uid)
	if missing {
		publicUID = tftypes.NewValue(tftypes.String, nil)
	}
	checkPendingGroup(t, state, private, uid, publicUID)
	return groupWaitPlan(t, run, state, private, !missing)
}

func TestInstanceGroupResumeMissingRefreshUID(t *testing.T) {
	p, run, first := startGroupResume(t)
	uid := first.uid
	var omitted atomic.Bool
	p.setAnswer(func(r *http.Request, body map[string]any) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+p.id) && body["state"] == creatingState && body["uid"] == uid {
			delete(body, "uid")
			omitted.Store(true)
		}
	})
	prior, private := run.read(first.state, first.private)
	if !omitted.Load() {
		t.Fatal("refresh never received the reply without uid")
	}
	groupResumeUIDPlan(t, run, prior, private, uid, true)

	// Restore only the UID. The same URI can now be promised again.
	p.setAnswer(nil)
	verified, proof := run.read(prior, private)
	groupResumeUIDPlan(t, run, verified, proof, uid, false)
}

func TestInstanceGroupResumeFinalUID(t *testing.T) {
	t.Run("unchanged", func(t *testing.T) { checkGroupFinalUID(t, false) })
	t.Run("changed", func(t *testing.T) { checkGroupFinalUID(t, true) })
}

func checkGroupFinalUID(t *testing.T, change bool) {
	t.Helper()
	p, run, first := startGroupResume(t)
	uid := first.uid
	prior, private := run.read(first.state, first.private)
	plan := groupResumeUIDPlan(t, run, prior, private, uid, false)
	result := confirmGroupResume(t, p, run, prior, plan, func(body map[string]any) {
		if change {
			body["uid"] = networkRecoveryTestNewUID
		}
	})
	if !change {
		resumeBindingSettlement(t, prior, result, resumeBindingURI)
		conforms(t, plan.state, result.state)
		return
	}
	errs := strings.ToLower(strings.Join(diagnosticErrors(result.diags), " "))
	if !strings.Contains(errs, "changed identity") && !strings.Contains(errs, "another object") {
		t.Errorf("expected an identity refusal on the final read, got %q", errs)
	}
	if !result.state.Equal(prior) || !r3Marker(t, result.private) {
		t.Error("the identity refusal changed prior state or cleared the unfinished create")
	}
}
