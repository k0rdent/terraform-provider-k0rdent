package provider

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// webhookPlanInputs is one plan of a subscription. Its state, when it has
// one, holds the `url` .../x and the secret version 1.
type webhookPlanInputs struct {
	secret  bool          // `secret_wo` is configured
	version tftypes.Value // `secret_wo_version` as configured
	moved   bool          // `url` isn't the one in state
	created bool          // nothing is in state
	off     bool          // the platform turned the subscription off
	until   string        // state's previous_secret_expires_at, "" for none
}

// plan runs ModifyPlan over the inputs. It answers what the plan said, each
// diagnostic as "severity at attribute: summary", every detail, and what the
// plan wrote: the paths that replace and whether any planned value moved.
func (c webhookPlanInputs) plan(t *testing.T) (said, details, wrote string) {
	t.Helper()
	r := &webhookSubscriptionResource{}
	url, secret, until := "https://hooks.example.test/x", tftypes.NewValue(tftypes.String, nil), tftypes.NewValue(tftypes.String, nil)
	if c.moved {
		url = "https://hooks.example.test/y"
	}
	if c.secret {
		secret = str(strings.Repeat("s", 40))
	}
	if c.until != "" {
		until = str(c.until)
	}
	overlap, active := tftypes.NewValue(tftypes.Bool, true), tftypes.NewValue(tftypes.Bool, !c.off)
	config, s := testValue(t, r, map[string]tftypes.Value{
		"url": str(url), "secret_wo": secret, "secret_wo_version": c.version, "rotation_overlap": overlap,
	})
	planned, _ := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str(url), "secret_wo_version": c.version,
		"rotation_overlap": overlap, nameIsActive: active, "previous_secret_expires_at": until,
	})
	state := tftypes.NewValue(s.Schema.Type().TerraformType(context.Background()), nil)
	if !c.created {
		state, _ = testValue(t, r, map[string]tftypes.Value{
			"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"), "secret_wo_version": num(1),
			"rotation_overlap": overlap, nameIsActive: active, "previous_secret_expires_at": until,
		})
	}
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: planned.Copy(), Schema: s.Schema}}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: config, Schema: s.Schema}, Plan: tfsdk.Plan{Raw: planned, Schema: s.Schema},
		State: tfsdk.State{Raw: state, Schema: s.Schema},
	}, &resp)
	for _, d := range resp.Diagnostics {
		at := ""
		if on, ok := d.(diag.DiagnosticWithPath); ok {
			at = on.Path().String()
		}
		said += fmt.Sprintf("%s at %s: %s\n", d.Severity(), at, d.Summary())
		details += d.Detail() + "\n"
	}
	return said, details, fmt.Sprintf("replaces %s, moved %t", resp.RequiresReplace, !resp.Plan.Raw.Equal(planned))
}

// A plan of a subscription says one thing at most, on the attribute it's
// about, and writes nothing unless it replaces a subscription the platform
// turned off. The first that applies is the one said: a version with no
// secret before anything read from state, a subscription turned off before
// the rotation planned with it, and a moved `url` as the new subscription it
// is, whatever state the old one was in. A second rotation inside an open
// overlap is warned about by the plan, naming when the overlap closes.
func TestAWebhookPlanSaysOneThingOnItsAttribute(t *testing.T) {
	t.Parallel()
	open := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	closed := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	none, unknown := tftypes.NewValue(tftypes.Number, nil), tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	const left = "replaces [], moved false"
	for name, c := range map[string]struct {
		webhookPlanInputs
		said, names, wrote string
	}{
		"a rotation inside an open overlap": {webhookPlanInputs{secret: true, version: num(2), until: open},
			"Warning at secret_wo_version: This rotation drops the secret the last one parked\n", "open until " + open + ",", left},
		"a rotation after the overlap closed":        {webhookPlanInputs{secret: true, version: num(2), until: closed}, "", "", left},
		"the applied version inside an open overlap": {webhookPlanInputs{secret: true, version: num(1), until: open}, "", "", left},
		"a moved url rotated inside an open overlap": {webhookPlanInputs{secret: true, version: num(2), until: open, moved: true}, "", "", left},
		"turned off and rotated inside an open overlap": {webhookPlanInputs{secret: true, version: num(2), until: open, off: true},
			"Warning at is_active: The platform turned this subscription off, so it's replaced\n", "Subscription " + testSubscriptionID + " gets",
			"replaces [is_active], moved true"},
		"turned off with no secret": {webhookPlanInputs{version: none, until: open, off: true},
			"Warning at is_active: The platform turned this subscription off\n", "Subscription " + testSubscriptionID + " gets", left},
		"turned off and moved with no secret": {webhookPlanInputs{version: none, off: true, moved: true},
			"Error at secret_wo: A new subscription needs a signing secret\n", "Terraform 1.11", left},
		"a create with no secret": {webhookPlanInputs{version: none, created: true},
			"Warning at secret_wo: A new subscription needs a signing secret\n", "Terraform 1.11", "replaces [], moved true"},
		"turned off, with a version only the apply knows and no secret": {webhookPlanInputs{version: unknown, off: true},
			"Error at secret_wo_version: secret_wo_version needs secret_wo\n", "Set both, or remove both.", left},
	} {
		said, details, wrote := c.plan(t)
		if said != c.said || wrote != c.wrote {
			t.Errorf("%s: the plan said %q and %s, want %q and %s", name, said, wrote, c.said, c.wrote)
		}
		if !strings.Contains(details, c.names) {
			t.Errorf("%s: the plan's detail doesn't name %q: %s", name, c.names, details)
		}
	}
}
