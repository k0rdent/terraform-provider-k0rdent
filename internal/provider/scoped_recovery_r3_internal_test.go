package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

func TestUnprovenCreatePinsTheFirstProvenUIDThroughResume(t *testing.T) {
	for _, kind := range unprovenKinds()[1:] {
		t.Run(kind.name, func(t *testing.T) { checkUnprovenResumeIdentity(t, kind) })
	}
}

func checkUnprovenResumeIdentity(t *testing.T, kind unprovenKind) {
	t.Helper()
	resume := prepareUnprovenResume(t, kind)
	resume.platform.readAs(namesIt)
	resume.platform.mu.Lock()
	start := resume.platform.reads
	resume.platform.onRead = func(read int) {
		if read > start+1 {
			resume.platform.shape = namesNoIDNorSelfLink
		}
	}
	resume.platform.mu.Unlock()
	resume.activate()

	plan := unprovenResumePlan(t, resume.read)
	req := resource.UpdateRequest{State: resume.read.State, Plan: plan, Private: resume.read.Private}
	resp := resource.UpdateResponse{State: tfsdk.State(plan), Private: resume.read.Private}
	before := len(resume.platform.sent)
	resume.r.Update(t.Context(), req, &resp)
	checkUnprovenResumeRefusal(t, resume, resp, before)
}

func checkUnprovenResumeRefusal(t *testing.T, resume unprovenResume, resp resource.UpdateResponse, before int) {
	t.Helper()
	if !resp.Diagnostics.HasError() {
		t.Errorf("the resume accepted another UID after omitting the generated ID: %v", resp.Diagnostics)
	}
	checkRefusedUnprovenState(t, resume.read.State, resp.State, resp.Diagnostics)
	if deletes, writes := resume.platform.sends(); deletes != 0 || writes != 0 || len(resume.platform.sent) != before {
		t.Errorf("the refused resume sent %d deletes, %d writes, and %d creates", deletes, writes, len(resume.platform.sent)-before)
	}
	if got := heldUID(t.Context(), resp.Private); got != unprovenOurUID {
		t.Errorf("held UID = %q, want the first proven UID %q", got, unprovenOurUID)
	}
	if got := heldMarker(t, resp.Private); got != "" {
		t.Errorf("the unproven marker survived a proven UID: %s", got)
	}
}
