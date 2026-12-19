package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestResumeSelfLink(t *testing.T) {
	for _, kind := range []string{"file store", "network", "instance group"} {
		for _, scenario := range []string{"stable", "changed", "disappeared", "populated", "mixed"} {
			if scenario == "mixed" && kind != "file store" {
				continue
			}
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				checkResumeSelfLink(t, kind, scenario)
			})
		}
	}
}

func checkResumeSelfLink(t *testing.T, kind, scenario string) {
	t.Helper()
	platform, run := resumableRunWithTimeouts(t, kind, nil)
	serveResumeLink(platform, kind, scenario)
	first := interruptedCreate(run, platform)
	if !r3Marker(t, first.private) {
		t.Fatalf("missing interrupted create: %v", diagnosticErrors(first.diags))
	}
	prior, private := run.read(first.state, first.private)
	old := stringFromState(t, prior, nameSelfLink)
	if (old == nil) != (scenario == "populated") {
		t.Fatal("unexpected refreshed link")
	}
	if scenario == "mixed" {
		run.config = withValues(t, run.config, map[string]tftypes.Value{"description": str("edit during recovery")})
	}
	plan := run.plan(prior, private)
	checkPlannedSelfLink(t, kind, scenario, old, plan.state)
	platform.settle()
	result := run.apply(t.Context(), prior, plan)
	checkLinkSettlement(t, platform, kind, scenario, old, result)
	refreshed, proof := run.read(result.state, result.private)
	next := run.plan(refreshed, proof)
	if len(next.replace) != 0 || !next.state.Equal(refreshed) {
		t.Fatalf("replan did not converge: %s", next.state)
	}

	if platform.sent(http.MethodPost, "") != 1 {
		t.Fatal("recovery repeated create")
	}
}

func serveResumeLink(platform *slowPlatform, kind, scenario string) {
	platform.answer = func(r *http.Request, body map[string]any) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/"+platform.id) {
			return
		}
		active := body["state"] == "active"
		if active && kind == "file store" {
			body["etag"] = "settled"
		}
		if scenario == "mixed" && platform.sent(http.MethodPatch, "") != 0 {
			body["description"] = "edit during recovery"
			body["selfLink"] = "https://api.example.invalid" + r.URL.Path
			return
		}
		switch {
		case scenario == "populated" && !active, scenario == "disappeared" && active:
			delete(body, "selfLink")
		case scenario == "changed" && active:
			body["selfLink"] = "https://api.example.invalid" + r.URL.Path
		default:
			body["selfLink"] = r.URL.Path
		}
	}
}

func checkPlannedSelfLink(t *testing.T, kind, scenario string, old *string, state tftypes.Value) {
	t.Helper()
	planned := recoveryValue(t, state, nameSelfLink)
	if scenario == "mixed" || scenario == "populated" {
		if planned.IsKnown() {
			t.Fatalf("expected unknown link, got %s", planned)
		}
	} else if !planned.Equal(str(*old)) {
		t.Errorf("planned link %s, want %s", planned, *old)
	}
	if kind == "file store" && recoveryValue(t, state, "etag").IsKnown() {
		t.Fatal("resume pinned the creating revision")
	}
}

func checkLinkSettlement(t *testing.T, platform *slowPlatform, kind, scenario string, old *string, result applied) {
	t.Helper()
	errs := diagnosticErrors(result.diags)
	if scenario == "changed" || scenario == "disappeared" {
		containsAll(t, "resume error", strings.Join(errs, "\n"), "self_link", "Plan again")
	} else if len(errs) > 0 {
		t.Fatal(errs)
	}
	if r3Marker(t, result.private) || stateOf(t, result.state) != "active" {
		t.Fatal("confirmed settlement lost")
	}
	if kind == "file store" && !recoveryValue(t, result.state, "etag").Equal(str("settled")) {
		t.Fatal("lost settled revision")
	}
	if scenario == "mixed" && platform.sent(http.MethodPatch, "") != 1 {
		t.Fatal("expected one metadata edit")
	}
	checkConfirmedSelfLink(t, scenario, platform.id, old, result.state)
}

func checkConfirmedSelfLink(t *testing.T, scenario, id string, old *string, state tftypes.Value) {
	t.Helper()
	got := stringFromState(t, state, nameSelfLink)
	switch scenario {
	case "disappeared":
		if got != nil {
			t.Fatalf("stale link %s", *got)
		}
	case "changed", "mixed":
		if got == nil || *got != "https://api.example.invalid"+*old {
			t.Fatal("changed link lost")
		}
	case "stable":
		if got == nil || *got != *old {
			t.Fatal("stable link lost")
		}
	case "populated":
		if got == nil || !strings.HasSuffix(*got, "/"+id) {
			t.Fatal("new link lost")
		}
	}
}

func TestResumeSelfLinkWithoutPromise(t *testing.T) {
	var ds diag.Diagnostics
	if resumeLinkChanged(t.Context(), tfsdk.Plan{Schema: schema.Schema{}}, tfsdk.State{}, &ds, nameSelfLink) || ds.HasError() {
		t.Fatalf("schema without self_link: %v", ds)
	}
	raw, spec := testValue(t, &fileStoreResource{}, map[string]tftypes.Value{nameSelfLink: str("/new")})
	fresh := tfsdk.State{Schema: spec.Schema, Raw: raw}
	for _, v := range []tftypes.Value{tftypes.NewValue(tftypes.String, nil), tftypes.NewValue(tftypes.String, tftypes.UnknownValue), str("")} {
		planned, _ := testValue(t, &fileStoreResource{}, map[string]tftypes.Value{nameSelfLink: v})
		plan := tfsdk.Plan{Schema: spec.Schema, Raw: planned}
		if resumeLinkChanged(t.Context(), plan, fresh, &ds, nameSelfLink) || ds.HasError() {
			t.Fatalf("unexpected mismatch for %s: %v", v, ds)
		}
	}
}
