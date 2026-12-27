package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

const (
	tenantGroupOwner = "tenant"
	vpcGroupOwner    = "vpc"
	resumeGroupPath  = "/v1/regions/test/projects/elsewhere/networking/security-groups/g1"
)

type securityGroupTagResume struct{ *resumeTagFixture }

func startSecurityGroupTagResume(t *testing.T, kind string) *securityGroupTagResume {
	t.Helper()
	w := &securityGroupTagResume{newResumeTagFixture(t, "security group", initialTagOwner)}
	p := w.platform
	p.setField("ownerKind", kind)
	p.setField("ruleCount", 0)
	p.setField("selfLink", resumeGroupPath)
	if kind == vpcGroupOwner {
		// Only the platform can create a VPC's default group.
		p.setField("tags", map[string]any{"team": "ml", "owner": initialTagOwner})
		p.set(creatingState)
		w.importGroup(t)
	} else {
		got := w.create(t)
		if !keptInterrupt(got.diags) || !r3Marker(t, got.private) || stateOf(t, got.state) != creatingState {
			t.Fatalf("expected an interrupted create kept untainted, got %v", diagnosticErrors(got.diags))
		}
		w.prior, w.private = w.run.read(got.state, got.private)
	}
	w.checkPending(t, kind)
	return w
}

func (w *securityGroupTagResume) importGroup(t *testing.T) {
	t.Helper()
	resp, err := w.run.ps.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{
		TypeName: w.run.typeName, ID: "test/elsewhere/" + w.platform.id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 || len(resp.ImportedResources) != 1 {
		t.Fatalf("expected one imported group, got %v", resp)
	}
	group := resp.ImportedResources[0]
	w.prior, w.private = w.run.read(w.run.value(group.State), group.Private)
}

func (w *securityGroupTagResume) checkPending(t *testing.T, kind string) {
	t.Helper()
	if stateOf(t, w.prior) != creatingState || !recoveryValue(t, w.prior, nameOwnerKind).Equal(str(kind)) {
		t.Fatalf("expected a creating %s group, got %s", kind, w.prior)
	}
	if kind == tenantGroupOwner && !r3Marker(t, w.private) {
		t.Fatal("refresh lost the interrupted create")
	}
	checkResumeTags(t, w.prior, initialTagOwner)
	w.checkWrites(t, 0)
}

func (w *securityGroupTagResume) observeSettlement(t *testing.T, uid string) *atomic.Bool {
	t.Helper()
	var active atomic.Bool
	w.platform.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodPatch {
			if req.URL.Path != resumeGroupPath {
				t.Errorf("PATCH targeted %s", req.URL.Path)
			}
			checkResumeTagPatch(t, body, active.Load())
		}
		if req.URL.Path != resumeGroupPath {
			return
		}
		if body["uid"] != uid {
			t.Error("security group UID changed")
		}
		if req.Method != http.MethodGet {
			return
		}
		switch body["state"] {
		case creatingState:
			// This GET still returns creating. The next one confirms settlement.
			w.platform.settle()
		case "active":
			active.Store(true)
		}
	})
	return &active
}

func (w *securityGroupTagResume) recover(t *testing.T, plan protoPlan, owner string, patches int) {
	t.Helper()
	if len(plan.replace) != 0 || plan.state.Equal(w.prior) {
		t.Fatal("expected an in-place recovery")
	}
	w.checkWrites(t, 0)
	uid := protocolPrivateUID(t, w.private)
	active := w.observeSettlement(t, uid)
	got := w.run.apply(t.Context(), w.prior, plan)
	if errs := diagnosticErrors(got.diags); len(errs) > 0 {
		t.Fatal(errs)
	}
	if !active.Load() || stateOf(t, got.state) != "active" || r3Marker(t, got.private) || protocolPrivateUID(t, got.private) != uid {
		t.Fatal("apply didn't finish recovery of the original group")
	}
	w.checkWrites(t, patches)
	w.checkConvergence(t, got, owner)
	w.checkWrites(t, patches)
	conforms(t, plan.state, got.state)
}

func TestSecurityGroupResumeKeepsKnownTags(t *testing.T) {
	w := startSecurityGroupTagResume(t, tenantGroupOwner)
	plan := w.run.plan(w.prior, w.private)
	w.recover(t, plan, initialTagOwner, 0)
}

func TestSecurityGroupResumeAppliesChangedDefaultTags(t *testing.T) {
	for _, phase := range []string{"known", "resolved_at_apply"} {
		t.Run(phase, func(t *testing.T) {
			w := startSecurityGroupTagResume(t, tenantGroupOwner)
			defaults := resumeOwnerDefaults(updatedTagOwner)
			if phase == "resolved_at_apply" {
				defaults = unknownResumeTags()
			}
			w.configure(t, defaults)
			w.prior, w.private = w.run.read(w.prior, w.private)
			w.checkPending(t, tenantGroupOwner)
			plan := w.run.plan(w.prior, w.private)
			if phase == "resolved_at_apply" {
				if recoveryValue(t, plan.state, tagsAllAttribute).IsKnown() {
					t.Fatal("plan promised unresolved defaults")
				}
				w.configure(t, resumeOwnerDefaults(updatedTagOwner))
				final := w.run.plan(w.prior, w.private)
				conforms(t, plan.state, final.state)
				plan = final
			}
			// Continue through apply even if planning already lost the edit.
			checkResumeTags(t, plan.state, updatedTagOwner)
			w.recover(t, plan, updatedTagOwner, 1)
		})
	}
}

func TestSecurityGroupResumeKeepsPlatformOwnedTags(t *testing.T) {
	w := startSecurityGroupTagResume(t, vpcGroupOwner)
	w.configure(t, resumeOwnerDefaults(updatedTagOwner))
	w.prior, w.private = w.run.read(w.prior, w.private)
	w.checkPending(t, vpcGroupOwner)
	plan := w.run.plan(w.prior, w.private)
	containsAll(t, "platform ownership warning", strings.Join(plan.warnings, "\n"), defaultTagsAttribute, "platform", updatedTagOwner)
	w.recover(t, plan, initialTagOwner, 0)
}
