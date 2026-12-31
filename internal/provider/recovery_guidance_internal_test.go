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
			warnings = append(warnings, e.warnTokenMatch)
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
	f.finish(t.Context(), convergingCreate{kind: "subnet", resourceName: "subnet", importID: func(id string) string { return "r/p/n/" + id }}, createdAs{id: "one"}, createRecording{plan: plan, state: &st, private: memPrivate{}, diags: &ds})
	if !ds.HasError() || !st.Raw.IsNull() || strings.Contains(diagText(ds), "untaint") || !strings.Contains(diagText(ds), "No state") {
		t.Errorf("null row got retained-row advice: %s", diagText(ds))
	}
}

// TestAnUnconfirmedCreateSaysHowTheNextRunFindsIt checks recovery advice after
// both the create response and the subsequent read are lost. Reuse the token
// to derive the same ID. For a configured ID without a token, use `adopt_uid`.
func TestAnUnconfirmedCreateSaysHowTheNextRunFindsIt(t *testing.T) {
	for name, tc := range map[string]struct {
		key           createKey
		says, silence string
	}{
		"derived ID":    {createKey{id: "tf-id", derived: true, durableToken: true}, "Plan again with the same", "import"},
		"configured ID": {createKey{id: "mine"}, "gives the `adopt_uid` line", createTokenAttribute},
	} {
		c := convergingCreate{kind: nameProject, key: tc.key, importID: func(id string) string { return "org/" + id }}
		var ds diag.Diagnostics
		c.addUnconfirmed(&ds, nil, errors.New("lost"), &createLookup{err: errors.New("unreadable")})
		text := diagText(ds)
		containsAll(t, name, text, "Nothing is recorded", tc.key.id, tc.says)
		if strings.Contains(text, tc.silence) {
			t.Errorf("%s: the error mentions %q: %s", name, tc.silence, text)
		}
	}
}
