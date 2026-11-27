package provider

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestFailedClusterCreateWarnsOnlyWithKeep(t *testing.T) {
	window := ProvisionalFailureWindow
	ProvisionalFailureWindow = 10 * time.Millisecond
	t.Cleanup(func() { ProvisionalFailureWindow = window })
	for _, mode := range []string{"", "taint", "keep"} {
		for _, token := range []string{"", "durable-token"} {
			t.Run(mode+"/"+token, func(t *testing.T) {
				platform := hardwarePlatform(t, "cluster")
				platform.createState = "failed"
				platform.body["operation"] = map[string]any{"executionId": "original", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
				platform.body["stateReason"] = "INSUFFICIENT_CAPACITY"
				platform.body["stateMessage"] = "no hosts available"
				set := map[string]tftypes.Value{}
				if mode != "" {
					set[onCreateTimeoutAttribute] = tftypes.NewValue(tftypes.String, mode)
				}
				if token != "" {
					set[createTokenAttribute] = tftypes.NewValue(tftypes.String, token)
				}
				run := hardwareRun(t, "cluster", platform, set, map[string]string{"create": "5s"})
				null := tftypes.NewValue(run.obj, nil)
				first := run.apply(context.Background(), null, run.plan(null, nil))
				errs := diagnosticErrors(first.diags)
				if (len(errs) == 0) != (mode == "keep") {
					t.Errorf("failed create errors = %v, want a warning only with keep", errs)
				}
				if got := stateOf(t, first.state); got != "failed" {
					t.Errorf("recorded state = %q, want failed", got)
				}
				var state map[string]tftypes.Value
				var uid string
				if err := first.state.As(&state); err != nil {
					t.Fatal(err)
				}
				if err := state["uid"].As(&uid); err != nil || uid == "" || uid != platform.body["uid"] {
					t.Errorf("recorded UID = %q (%v), platform UID = %v", uid, err, platform.body["uid"])
				}
				var text string
				for _, d := range first.diags {
					text += d.Summary + ": " + d.Detail + "\n"
				}
				containsAll(t, "failed create", text, "INSUFFICIENT_CAPACITY", "no hosts available", "replace")
				if strings.Contains(text, "terraform untaint") || strings.Contains(text, "terraform import") {
					t.Errorf("failed create advises manual recovery:\n%s", text)
				}
				if n := platform.sent(http.MethodDelete, ""); n != 0 {
					t.Errorf("create sent %d deletes, want none", n)
				}
				refreshed, private := run.read(first.state, first.private)
				planned := run.plan(refreshed, private)
				if (len(planned.replace) != 0) != (mode == "keep") {
					t.Errorf("plan replacements = %v, want a private mark only with keep", planned.replace)
				}
				if mode == "keep" {
					checkKeptCreatePlans(t, run, platform, refreshed, private, token != "")
					platform.settle()
					if got := run.plan(refreshed, private); len(got.replace) != 0 {
						t.Error("a plan without refresh replaced a platform cluster that recovered")
					}
					platform.set("failed")
					platform.body["stateReason"] = "CANCELLED"
					cancelled, cancelledPrivate := run.read(refreshed, private)
					if got := run.plan(cancelled, cancelledPrivate); len(got.replace) != 0 {
						t.Error("a cancelled cluster's plan replaced it")
					}
					platform.body["stateReason"] = "INSUFFICIENT_CAPACITY"
					oldUID := platform.body["uid"]
					platform.body["uid"] = "00000000-0000-4000-8000-00000000000b"
					if got := run.plan(refreshed, private); len(got.replace) != 0 {
						t.Error("the plan replaced a cluster with a different UID")
					}
					platform.body["uid"] = oldUID
				}
				platform.settle()
				active, private := run.read(refreshed, private)
				if got := stateOf(t, active); got != "active" {
					t.Fatalf("recovered state = %q, want active", got)
				}
				if got := run.plan(active, private); len(got.replace) != 0 || !got.state.Equal(active) {
					t.Error("the recovered cluster didn't plan an empty change")
				}
				platform.set("failed")
				later, private := run.read(active, private)
				if got := run.plan(later, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
					t.Error("a failure after recovery should plan a wait without replacing the cluster")
				}
			})
		}
	}
	t.Run("durable token recovery doesn't prove the create failed", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.conflictOnCreate = true
		platform.settle()
		platform.set("failed")
		platform.body["tags"] = map[string]any{createTokenTag(): "durable-token"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			createTokenAttribute:     tftypes.NewValue(tftypes.String, "durable-token"),
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		adopted := run.apply(context.Background(), null, run.plan(null, nil))
		if errs := diagnosticErrors(adopted.diags); len(errs) != 0 || stateOf(t, adopted.state) != "failed" {
			t.Fatalf("adopting failed cluster didn't record state without error: %v", errs)
		}
		refreshed, private := run.read(adopted.state, adopted.private)
		if got := run.plan(refreshed, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
			t.Error("the next plan should wait for the adopted cluster without replacing it")
		}
	})
	t.Run("a cancelled create doesn't set a failed create mark", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "failed"
		platform.body["stateReason"] = "CANCELLED"
		platform.body["operation"] = map[string]any{"executionId": "original", "status": "cancelled"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		cancelled := run.apply(context.Background(), null, run.plan(null, nil))
		if errs := diagnosticErrors(cancelled.diags); len(errs) != 0 || stateOf(t, cancelled.state) != "failed" {
			t.Fatalf("the cancelled create didn't record failed state without an error: %v", errs)
		}
		var marks map[string]json.RawMessage
		if err := json.Unmarshal(cancelled.private, &marks); err != nil {
			t.Fatal(err)
		}
		if _, marked := marks[failedCreateKey]; marked {
			t.Error("the cancelled create set the failed-create mark")
		}
	})
	t.Run("a successful replacement carries no failed create mark", func(t *testing.T) {
		platform := hardwarePlatform(t, "cluster")
		platform.createState = "failed"
		platform.body["operation"] = map[string]any{"executionId": "original", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
		run := hardwareRun(t, "cluster", platform, map[string]tftypes.Value{
			onCreateTimeoutAttribute: tftypes.NewValue(tftypes.String, "keep"),
		}, map[string]string{"create": "5s"})
		null := tftypes.NewValue(run.obj, nil)
		first := run.apply(context.Background(), null, run.plan(null, nil))
		refreshed, private := run.read(first.state, first.private)
		replace := run.plan(refreshed, private)
		if len(replace.replace) != 1 {
			t.Fatal("failed cluster didn't plan replacement")
		}
		var prior map[string][]byte
		if err := json.Unmarshal(replace.private, &prior); err != nil || len(prior[failedCreateKey]) == 0 {
			t.Fatalf("the replacement lost the prior failed-create mark: %v", err)
		}
		prior[failedCreateKey] = []byte(`{"uid":"00000000-0000-4000-8000-00000000000b","execution":"original","completedAt":"2026-01-01T00:00:00Z"}`)
		wrongMarker, err := json.Marshal(prior)
		if err != nil {
			t.Fatal(err)
		}
		if got := run.plan(refreshed, wrongMarker); len(got.replace) != 0 {
			t.Error("a mark for the wrong UID allowed replacement")
		}
		platform.reap()
		platform.body["uid"] = "00000000-0000-4000-8000-00000000000b"
		platform.createState = "active"
		create := run.plan(null, replace.private)
		second := run.apply(context.Background(), null, create)
		if errs := diagnosticErrors(second.diags); len(errs) != 0 || stateOf(t, second.state) != "active" {
			t.Fatalf("the replacement didn't complete: %v", errs)
		}
		var marks map[string]json.RawMessage
		if err := json.Unmarshal(second.private, &marks); err != nil {
			t.Fatal(err)
		}
		if _, stale := marks[failedCreateKey]; stale {
			t.Error("the replacement inherited the failed-create mark")
		}
		platform.set("failed")
		later, private := run.read(second.state, second.private)
		if got := run.plan(later, private); len(got.replace) != 0 || stateOf(t, got.state) != "(known after apply)" {
			t.Error("a failure after successful replacement should plan a wait without another replacement")
		}
	})
}

func TestFailedCreateMarkMustBelongToHeldUID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	private := memPrivate{}
	mark := failedCreateMark{UID: "held", Execution: "original", CompletedAt: time.Unix(1, 0).UTC()}
	if ds := recordFailedCreate(ctx, private, mark); ds.HasError() {
		t.Fatal(ds)
	}
	if ds := recordUID(ctx, private, "held"); ds.HasError() {
		t.Fatal(ds)
	}
	if got := heldFailedCreate(ctx, private); got != mark {
		t.Fatalf("matching mark = %+v, want %+v", got, mark)
	}
	if ds := recordUID(ctx, private, "another"); ds.HasError() {
		t.Fatal(ds)
	}
	if got := heldFailedCreate(ctx, private); !got.missing() {
		t.Fatalf("the row held another UID but accepted mark %+v", got)
	}
}

func checkKeptCreatePlans(t *testing.T, run *protocolRun, platform *slowPlatform, refreshed tftypes.Value, private []byte, token bool) {
	t.Helper()
	original := run.config
	defer func() { run.config = original }()
	var attrs map[string]tftypes.Value
	if err := original.As(&attrs); err != nil {
		t.Fatal(err)
	}
	kept := maps.Clone(attrs)
	kept[onFailedAttribute] = tftypes.NewValue(tftypes.String, "keep")
	run.config = tftypes.NewValue(run.obj, kept)
	if got := run.plan(refreshed, private); len(got.replace) != 0 {
		t.Error("on_failed keep didn't suppress failed-create replacement")
	}
	if !token {
		return
	}
	adopt := maps.Clone(attrs)
	adopt[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	run.config = tftypes.NewValue(run.obj, adopt)
	planned := run.plan(refreshed, private)
	if len(planned.replace) != 0 || stateOf(t, planned.state) != "failed" {
		t.Fatal("adopt-only didn't keep the failed cluster as it is")
	}
	got := run.apply(context.Background(), refreshed, planned)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 || stateOf(t, got.state) != "failed" {
		t.Fatalf("adopting the failed cluster changed its state or errored: %v", errs)
	}
	if platform.sent(http.MethodPost, "") != 1 || platform.sent(http.MethodPatch, "") != 0 || platform.sent(http.MethodDelete, "") != 0 {
		t.Error("the adopt apply wrote to the platform")
	}
}
