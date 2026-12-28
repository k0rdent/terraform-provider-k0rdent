package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// importAgain replaces the row with one that `terraform import` makes.
func (w *ownedWorld) importAgain() {
	w.t.Helper()
	parts := []string{rowText(w.t, w.row, nameRegion), rowText(w.t, w.row, nameProject)}
	switch w.cell.Kind.Name {
	case ownership.Subnet:
		parts = append(parts, rowText(w.t, w.row, nameNetwork))
	case ownership.VPCPeering:
		parts = append(parts, rowText(w.t, w.row, "vpc"))
	}
	p := w.core().start()
	resp, err := p.ps.ImportResourceState(w.t.Context(), &tfprotov6.ImportResourceStateRequest{
		TypeName: p.typeName, ID: strings.Join(append(parts, w.at), "/"),
	})
	if err != nil {
		w.t.Fatal(err)
	}
	if errs := diagnosticErrors(resp.Diagnostics); len(errs) > 0 || len(resp.ImportedResources) != 1 {
		w.t.Fatalf("the import returned %d rows: %v", len(resp.ImportedResources), errs)
	}
	got := resp.ImportedResources[0]
	w.row = &coreRow{value: p.value(got.State), private: got.Private}
}

// TestAnImportedFailedObjectFailsTheApply checks that a persistent failure
// after import produces a plan warning and an apply error without writes.
// Destroy remains available.
func TestAnImportedFailedObjectFailsTheApply(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Network, ownership.Subnet, ownership.VPCPeering, ownership.InstanceGroup} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.ReadyRow, ownership.FailedLater, ownership.NoProof)
			w.importAgain()
			// The second apply starts from the row that the first one saved.
			for range 2 {
				done := w.apply()
				if len(done.planErrs) != 0 || !strings.Contains(strings.Join(done.planWarns, "\n"), stillFailedSummary(kind)) {
					t.Fatalf("planned with errors %q, warnings %q", done.planErrs, done.planWarns)
				}
				if done.action != coreUpdate || !strings.Contains(strings.Join(done.applyErrs, "\n"), "the platform lost it") {
					t.Fatalf("the %s applied with errors %q, want the platform's reason", done.action, done.applyErrs)
				}
				if done.row == nil || done.row.tainted || w.boundTo(done.row) != w.uid || w.sent() != "" {
					t.Fatalf("sent %q and left the row %v", w.sent(), done.row)
				}
			}
			if gone := w.core().destroy(t.Context(), w.row); gone.failed() || gone.row != nil || w.liveUID() != "" {
				t.Errorf("the destroy left %q with errors %q %q", w.liveUID(), gone.planErrs, gone.applyErrs)
			}
		})
	}
}

// The platform can bring an object back after the plan.
func TestAnObjectThatRecoversAfterThePlanPasses(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Network, ownership.Subnet, ownership.VPCPeering, ownership.InstanceGroup} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.ReadyRow, ownership.FailedLater, ownership.NoProof)
			w.between = w.p.showTheTruth
			w.applies()
			w.between = nil
			w.settled()
			if w.sent() != "" {
				t.Errorf("sent %q", w.sent())
			}
		})
	}
}

// A failed object that the platform made for a cluster isn't this
// configuration's to repair, so its row plans no change.
func TestAFailedObjectOfThePlatformPlansNothing(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{ownership.Network, ownership.Subnet} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			w := start(t, kind, ownership.ReadyRow, ownership.FailedLater, ownership.NoProof)
			w.p.showAs(w.uid, func(o map[string]any) { o["clusterId"] = foreignUID })
			if done := w.apply(); done.failed() || done.action != coreNoOp {
				t.Errorf("planned %s, errors %q %q", done.action, done.planErrs, done.applyErrs)
			}
		})
	}
}
