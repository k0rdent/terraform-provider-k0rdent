package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestWebhookStoppedMoveUsesTheKeptRowsFinalPlan(t *testing.T) {
	if openAliasPlans() == nil {
		t.Skip("the test runner has no shared alias directory")
	}
	for _, name := range []string{"no keeper", "same row", "kept", "removed", "replaced", "replacement create"} {
		t.Run(name, func(t *testing.T) {
			// The old row was planned for removal before the other row
			// could be counted. Apply starts with a separate provider.
			plan := &Meta{command: thisCommand(), Endpoint: t.TempDir()}
			apply := &Meta{command: plan.command, Endpoint: plan.Endpoint, takeovers: &takeovers{}}
			ctx := context.WithValue(t.Context(), aliasApplyKey{}, apply)
			root, dir := plan.aliasObject(ownUID, webhookMovePlanKind)
			t.Cleanup(func() {
				if err := root.RemoveAll(dir); err != nil {
					t.Error(err)
				}
			})

			req := resource.DeleteRequest{}
			resp := &resource.DeleteResponse{}
			initPrivate(&req.Private)
			initPrivate(&resp.Private)
			if ds := movingRemovedKey.set(ctx, req.Private, true); ds.HasError() {
				t.Fatal(ds)
			}
			if ds := takenOverKey.set(ctx, req.Private, "old"); ds.HasError() {
				t.Fatal(ds)
			}
			if name != "no keeper" {
				recordWebhookKeeperPlan(t, plan, name)
			}
			_, done, deletes := apply.startDelete(ctx, "webhook subscription", deleteIdentity{id: ownUID, uid: ownUID}, req, resp)
			done()
			if deletes {
				t.Fatal("the old row could send a delete")
			}
			if name == "kept" {
				if resp.Diagnostics.HasError() || len(resp.Diagnostics) != 1 || !strings.Contains(resp.Diagnostics[0].Detail(), "sent no delete") {
					t.Fatalf("the old row did not retire after takeover: %v", resp.Diagnostics)
				}
			} else if !resp.Diagnostics.HasError() {
				t.Fatal("the old row went away without a keeper")
			}
		})
	}
}

func recordWebhookKeeperPlan(t *testing.T, meta *Meta, change string) {
	t.Helper()
	ctx := t.Context()
	row := &tfprotov6.DynamicValue{JSON: []byte("{}")}
	req := &tfprotov6.PlanResourceChangeRequest{TypeName: ResourceName(webhookSubscriptionResourceSuffix), PriorState: row}
	private, err := setPrivateValue(nil, uidKey.name, ownUID)
	if err != nil {
		t.Fatal(err)
	}
	mark := "new"
	if change == "same row" {
		mark = "old"
	}
	private, err = setPrivateValue(private, takenOverKey.name, mark)
	if err != nil {
		t.Fatal(err)
	}
	resp := &tfprotov6.PlanResourceChangeResponse{PlannedState: row, PlannedPrivate: private}
	meta.recordWebhookTakeoverPlan(ctx, req, resp)
	switch change {
	case "removed":
		resp.PlannedState = nil
	case "replaced":
		resp.RequiresReplace = []*tftypes.AttributePath{tftypes.NewAttributePath().WithAttributeName("url")}
	case "replacement create":
		req.PriorState = nil
	default:
		return
	}
	meta.recordWebhookTakeoverPlan(ctx, req, resp)
}
