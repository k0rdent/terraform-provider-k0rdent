package provider

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

func TestReplacementWarningsExplainBothOrders(t *testing.T) {
	for _, kind := range []string{"cluster", "network"} {
		e := existing{kind: kind, id: "one", state: creatingState, tagged: true}
		warnings := []func(*diag.Diagnostics){e.warnReplacing, e.warnUnownedReplacement}
		if kind == nameCluster {
			warnings = append(warnings, func(ds *diag.Diagnostics) { e.warnTokenMatch(ds, false) })
		}
		for _, warn := range warnings {
			var ds diag.Diagnostics
			warn(&ds)
			text := strings.ToLower(diagText(ds))
			containsAll(t, kind, text, "destroy-first", "create-before-destroy", "untaint", "can destroy")
			if kind != "cluster" && strings.Contains(text, onDestroyBusyAttribute) {
				t.Error(text)
			}
		}
	}
	if strings.Contains(untaintAdvice("network", "network"), onDestroyBusyAttribute) {
		t.Error("network has no cluster busy policy")
	}
}

func TestUnprovedConfiguredStopGivesNoUntaint(t *testing.T) {
	var ds diag.Diagnostics
	plan := finishPlan(t)
	st := tfsdk.State{Schema: plan.Schema}
	f := createFinish[finishModel]{wait: func(_ context.Context, _ string) error { return stoppedWaiting{last: creatingState} }}
	f.finish(t.Context(), convergingCreate{kind: "subnet", resourceName: "subnet", importID: func(id string) string { return "r/p/n/" + id }}, createDone, createdAs{id: "one"}, createRecording{plan: plan, state: &st, private: memPrivate{}, diags: &ds})
	if !ds.HasError() || !st.Raw.IsNull() || strings.Contains(diagText(ds), "untaint") || !strings.Contains(diagText(ds), "No state") {
		t.Errorf("null row got retained-row advice: %s", diagText(ds))
	}
}

func TestDerivedImportOnlyRecoveryUsesScope(t *testing.T) {
	for _, prefix := range []string{"org/", "r/p/network/"} {
		c := convergingCreate{kind: "project", key: createKey{id: "tf-id", derived: true, durableToken: true}, requireImport: true, importID: func(id string) string { return prefix + id }}
		var ds diag.Diagnostics
		c.addUnconfirmed(&ds, errors.New("lost"), &createLookup{err: errors.New("unreadable")})
		containsAll(t, "import", diagText(ds), "Nothing is recorded", "terraform import <address> "+prefix+"tf-id")
		if strings.Contains(diagText(ds), "next apply can recover") {
			t.Error(diagText(ds))
		}
	}
}
