package provider

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestVPCBindingResumePollsWithoutResubmitting(t *testing.T) {
	for _, operation := range []string{"create", "update", "deleting render"} {
		t.Run(operation, func(t *testing.T) { checkVPCBindingResume(t, operation) })
	}
}

func checkVPCBindingResume(t *testing.T, operation string) {
	t.Helper()
	platform, run, first := startVPCBindingResume(t, operation)
	if len(diagnosticErrors(first.diags)) == 0 {
		t.Fatal("the binding render didn't stop")
	}
	if !r3BindingMarker(t, first.private) {
		t.Fatalf("the accepted binding saved no pending-render marker: %s", protoDiagText(first.diags))
	}
	if operation == "deleting render" {
		platform.set("deleting")
	}
	refreshed, refreshedPrivate := run.read(first.state, first.private)
	planned := run.plan(refreshed, refreshedPrivate)
	if planned.state.Equal(refreshed) {
		t.Fatal("the pending render planned no recovery")
	}
	posts := platform.sent(http.MethodPost, "")
	platform.settle()
	finished := run.apply(context.Background(), refreshed, planned)
	checkVPCBindingFinished(t, platform, run, finished, posts)
}

// A failed VPC won't render the binding, so the plan stops waiting for it.
func TestAFailedVPCEndsTheWaitForItsBinding(t *testing.T) {
	platform, run, first := startVPCBindingResume(t, "create")
	platform.set("failed")
	failed, _ := run.read(first.state, first.private)
	if state := stateOf(t, failed); state != failedState {
		t.Fatalf("refresh saved state %q, want failed", state)
	}
	if planned := run.plan(failed, first.private); r3BindingMarker(t, planned.private) {
		t.Error("the plan still waits for a failed VPC")
	}
}

func startVPCBindingResume(t *testing.T, operation string) (*slowPlatform, *protocolRun, applied) {
	t.Helper()
	k := pendingKinds()["VPC security group binding"]
	platform := &slowPlatform{t: t, id: "v1", body: maps.Clone(k.body)}
	set := k.plan(t, k.build(&Meta{}))
	run := newProtocolRun(t, platform.serve().URL, vpcSecurityGroupsResourceSuffix, set, nil)
	var prior tftypes.Value
	var private []byte
	if operation == "update" {
		prior, private = createSettledBinding(t, platform, run)
		values := map[string]tftypes.Value{}
		if err := run.config.As(&values); err != nil {
			t.Fatal(err)
		}
		values["security_groups"] = tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("g2")})
		run.config = tftypes.NewValue(run.obj, values)
		platform.createState = "updating"
	} else {
		prior = tftypes.NewValue(run.obj, nil)
	}
	plan := run.plan(prior, private)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	platform.setAnswer(func(req *http.Request, body map[string]any) {
		if operation == "update" && req.Method == http.MethodPost {
			body["securityGroups"] = []any{"g2"}
			platform.setField("securityGroups", body["securityGroups"])
		}
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+platform.id) &&
			(body["state"] == "creating" || body["state"] == "updating") {
			cancel()
		}
	})
	first := run.apply(ctx, prior, plan)
	platform.setAnswer(nil)
	return platform, run, first
}

func createSettledBinding(t *testing.T, platform *slowPlatform, run *protocolRun) (tftypes.Value, []byte) {
	t.Helper()
	platform.answer = func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodPost {
			body["state"] = "active"
			platform.settle()
		}
	}
	created := run.apply(context.Background(), tftypes.NewValue(run.obj, nil), run.plan(tftypes.NewValue(run.obj, nil), nil))
	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("initial binding: %v", errs)
	}
	platform.setAnswer(nil)
	return created.state, created.private
}

func checkVPCBindingFinished(t *testing.T, platform *slowPlatform, run *protocolRun, finished applied, posts int) {
	t.Helper()
	if errs := diagnosticErrors(finished.diags); len(errs) != 0 {
		t.Fatalf("the binding render didn't finish: %v", errs)
	}
	if got := platform.sent(http.MethodPost, ""); got != posts {
		t.Errorf("the resumed binding sent another POST, total %d", got)
	}
	if got := stateOf(t, finished.state); got != "active" {
		t.Errorf("binding state = %q, want active", got)
	}
	if r3BindingMarker(t, finished.private) {
		t.Error("the settled binding retained its pending-render marker")
	}
	refreshed, refreshedPrivate := run.read(finished.state, finished.private)
	if next := run.plan(refreshed, refreshedPrivate); !next.state.Equal(refreshed) {
		t.Error("the settled binding planned another update")
	}
}

func r3BindingMarker(t *testing.T, raw []byte) bool {
	t.Helper()
	var keys map[string][]byte
	if err := json.Unmarshal(raw, &keys); err != nil {
		t.Fatal(err)
	}
	var marked bool
	if err := json.Unmarshal(keys["binding_render"], &marked); err != nil && len(keys["binding_render"]) != 0 {
		t.Fatal(err)
	}
	return marked
}

func TestBindingSettledBeforeRefreshChecksTheAcceptedList(t *testing.T) {
	platform, run, first := startVPCBindingResume(t, "create")
	platform.settle()
	platform.setField("securityGroups", []any{"g2"})
	refreshed, private := run.read(first.state, first.private)
	if !r3BindingMarker(t, private) {
		t.Fatal("refresh forgot the accepted target on divergence")
	}
	got := run.apply(t.Context(), refreshed, run.plan(refreshed, private))
	if len(diagnosticErrors(got.diags)) == 0 || r3BindingMarker(t, got.private) || platform.sent(http.MethodPost, "") != 1 {
		t.Fatalf("wanted divergence without a second write, got %s", protoDiagText(got.diags))
	}
}
