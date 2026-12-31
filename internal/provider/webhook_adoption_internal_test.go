package provider

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// A subscription has no name, so only its UUID can show that two addresses
// would hold one. Removing either address would delete it for both.

// adoptableWebhook is a subscription that a configuration names in `adopt_uid`.
func adoptableWebhook(t *testing.T) *ownedWorld {
	t.Helper()
	return start(t, ownership.Webhook, ownership.NoRow, ownership.Ready, ownership.UIDProof)
}

func planTwice(t *testing.T, p *protocolRun) (first, second protoPlan) {
	t.Helper()
	null := tftypes.NewValue(p.obj, nil)
	first = p.plan(null, nil)
	second, errs := p.tryPlanBeside(null, nil)
	if len(errs) > 0 {
		t.Fatalf("a refusal here would stop `terraform destroy`: %q", errs)
	}
	return first, second
}

func TestTwoNewAddressesCantAdoptOneWebhook(t *testing.T) {
	t.Parallel()
	w := adoptableWebhook(t)
	_, second := planTwice(t, w.core().start())
	containsAll(t, "the second plan", strings.Join(second.warnings, "\n"), "Two addresses adopt one webhook subscription", w.uid)

	// The apply plans both again. If `adopt_uid` was unknown before, these are
	// the first plans that know it.
	p := w.core().start()
	first, second := planTwice(t, p)
	null := tftypes.NewValue(p.obj, nil)
	kept := p.apply(t.Context(), null, first)
	if errs := diagnosticErrors(kept.diags); len(errs) > 0 {
		t.Fatalf("the first takeover failed: %q", errs)
	}
	refused := p.apply(t.Context(), null, second)
	if !refused.state.IsNull() {
		t.Errorf("the second address holds the subscription too: %s", refused.state)
	}
	containsAll(t, "the refusal", strings.Join(diagnosticErrors(refused.diags), "\n"), "Two addresses adopt one webhook subscription", w.uid)
	if got := w.sent(); got != "rotate" {
		t.Errorf("sent %q, want the first address's rotation alone", got)
	}
}

// TestANewAddressCantAdoptAWebhookThatARowHolds checks that planning rejects a
// second address for a subscription held by an unchanged row. Apply skips
// unchanged rows.
func TestANewAddressCantAdoptAWebhookThatARowHolds(t *testing.T) {
	t.Parallel()
	for name, rowFirst := range map[string]bool{"the row is planned first": true, "the new address is planned first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.Webhook, ownership.ReadyRow, ownership.Ready, ownership.NoProof)
			p := w.core().start()
			null := tftypes.NewValue(p.obj, nil)
			adopting := maps.Clone(w.config)
			adopting[adoptUIDAttribute] = w.uid
			held, added := p.config, tfValue(t, "", p.obj, adopting)
			value, private := p.read(w.row.value, w.row.private)
			ask := func(config, prior tftypes.Value, private []byte) []string {
				p.config = config
				_, errs := p.tryPlanBeside(prior, private)
				return errs
			}
			var early, late []string
			if rowFirst {
				early, late = ask(held, value, private), ask(added, null, nil)
			} else {
				early, late = ask(added, null, nil), ask(held, value, private)
			}
			if len(early) > 0 {
				t.Errorf("the first of the two plans failed: %q", early)
			}
			containsAll(t, "the refusal", strings.Join(late, "\n"), "webhook subscription", w.uid, "`adopt_uid`", "-refresh=false")
		})
	}
}

// TestAnAdoptedWebhookCanBeReplaced checks that leaving `adopt_uid` set after
// takeover still permits replacement.
func TestAnAdoptedWebhookCanBeReplaced(t *testing.T) {
	t.Parallel()
	w := adoptableWebhook(t)
	w.applies()
	w.settled()
	w.set(map[string]any{"event_types": []any{"io.k0rdent.cluster.failed.v1"}})
	w.p.forget()
	w.applies()
	if got := w.sent(); got != "delete, create" {
		t.Errorf("sent %q, want a replacement", got)
	}
	w.settled()
}

func TestAWebhookTakeoverRefusesASecretRotatedMeanwhile(t *testing.T) {
	t.Parallel()
	w := adoptableWebhook(t)
	rotated := false
	w.p.gate = func(string) {
		if rotated || w.sent() != "rotate" {
			return
		}
		rotated = true
		w.p.must("POST", w.kind.collection+"/"+w.uid+"/rotate", map[string]any{"secret": strings.Repeat("somebody-elses-", 4)})
	}
	done := w.apply()
	w.p.openGate()
	if !rotated {
		t.Fatal("nothing was read after the rotation")
	}
	if done.row != nil || len(done.applyErrs) == 0 {
		t.Fatalf("the takeover saved the row %+v over another secret: %q", done.row, done.applyErrs)
	}
	containsAll(t, "the error", strings.Join(done.applyErrs, "\n"), "secret_version", "rotated")
	w.applies()
	w.settled()
}

func TestAWebhookTakeoverNeedsAVersionToNameAnotherRotation(t *testing.T) {
	t.Parallel()
	one := int64(1)
	version := func(v types.Int64) (m webhookSubscriptionModel) {
		m.SecretVersion = v
		return m
	}
	for name, tc := range map[string]struct {
		before        *int64
		rotated, read types.Int64
		want          string
	}{
		"confirmed":                {&one, types.Int64Value(2), types.Int64Value(2), ""},
		"unread answer, confirmed": {&one, types.Int64Null(), types.Int64Value(2), ""},
		"another rotation":         {&one, types.Int64Value(2), types.Int64Value(3), "rotated during the takeover"},
		"list without a version":   {&one, types.Int64Null(), types.Int64Null(), "Could not confirm"},
		"no version before":        {nil, types.Int64Null(), types.Int64Value(2), "Could not confirm"},
		"no version anywhere":      {nil, types.Int64Null(), types.Int64Null(), "Could not confirm"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var ds diag.Diagnostics
			kept := keptWebhookSecret(webhook.Subscription{SecretVersion: tc.before}, version(tc.rotated), version(tc.read), &ds)
			if kept != (tc.want == "") || !kept && !strings.Contains(ds.Errors()[0].Summary(), tc.want) {
				t.Errorf("kept = %t with %v, want %q", kept, ds, tc.want)
			}
		})
	}
}

// TestARepeatedWebhookTakeoverWarnsOfTheParkedSecret checks the warning about
// invalidating the previously retained secret. Receivers may still use it
// after an interrupted takeover.
func TestARepeatedWebhookTakeoverWarnsOfTheParkedSecret(t *testing.T) {
	t.Parallel()
	w := adoptableWebhook(t)
	if first := createPlanSays(t, w); strings.Contains(first, "parked") {
		t.Errorf("a subscription without a parked secret got the warning: %s", first)
	}
	_, _, last := adoptableWebhook(t).stopBefore(0)
	done, _, _ := w.stopBefore(last)
	if done.row != nil || w.sent() != "rotate" {
		t.Fatalf("want a takeover stopped after its rotation, sent %q", w.sent())
	}
	stopped := strings.Join(done.applyErrs, "\n")
	containsAll(t, "the error of the stopped takeover", stopped, "Could not finish taking over", w.uid,
		"Give the receivers `secret_wo` before the next apply", "rotates again")
	until, ok := w.live()["previous_secret_expires_at"].(string)
	if _, err := time.Parse(time.RFC3339, until); !ok || err != nil {
		t.Fatalf("the platform parked no secret: %v", w.live())
	}
	containsAll(t, "the error of the stopped takeover", stopped, until)
	containsAll(t, "the next plan", createPlanSays(t, w), "parked", until)

	// The next plain apply rotates the secret again to complete the takeover.
	// The platform retains only one previous secret, so receivers can no
	// longer use the original secret.
	w.p.forget()
	w.applies()
	if got, version := w.sent(), fmt.Sprint(w.live()["secret_version"]); got != "rotate" || version != "3" {
		t.Errorf("the retry sent %q and left secret_version %s, want one rotation and 3", got, version)
	}
	w.keeps(w.uid)
	w.settled()
}

func createPlanSays(t *testing.T, w *ownedWorld) string {
	t.Helper()
	p := w.core().start()
	return strings.Join(p.plan(tftypes.NewValue(p.obj, nil), nil).warnings, "\n")
}

// TestTwoNewAddressesCantAdoptOneInstanceGroup checks that duplicate ID
// detection covers adoption. A matching `adopt_uid` still requires the
// instance group's ID.
func TestTwoNewAddressesCantAdoptOneInstanceGroup(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.InstanceGroup, ownership.NoRow, ownership.Ready, ownership.UIDProof)
	p := w.core().start()
	null := tftypes.NewValue(p.obj, nil)
	p.plan(null, nil)
	_, errs := p.tryPlanBeside(null, nil)
	containsAll(t, "the refusal", strings.Join(errs, "\n"), "Two addresses use the same ID", w.id)
}

func TestStoppedWebhookTakeoverOnlyDescribesTheSubscriptionItFound(t *testing.T) {
	var ds diag.Diagnostics
	stopWebhookTakeover(identityHeld, types.StringNull(), &ds)
	detail := diagText(ds)
	containsAll(t, "the stopped takeover", detail, identityHeld, "No state was recorded", "may have rotated", "Give the receivers")
	if strings.Contains(detail, "nothing was deleted") {
		t.Fatalf("the takeover cannot account for an earlier replacement delete: %s", detail)
	}
}
