package provider

import (
	"context"
	"path"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestStoppedCreateReservesUIDAfterReadBudget(t *testing.T) {
	t.Parallel()
	ctx, meta, alias := stoppedCreateAlias(t)
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), time.Now().Add(-time.Second))
	defer cancel()
	private := memPrivate{}
	var diags diag.Diagnostics
	if !meta.takeovers.takeForCreate(ctx, ownUID, private, &diags) || diags.HasError() {
		t.Fatalf("an exhausted read budget refused the proven UID: %v", diags)
	}
	requireAliasClaim(t, alias, private)
}

func TestStoppedClusterCreateReservesUIDLearnedDuringWait(t *testing.T) {
	t.Parallel()
	ctx, meta, alias := stoppedCreateAlias(t)
	resp := &resource.CreateResponse{}
	initPrivate(&resp.Private)
	resp.State.Raw = tftypes.NewValue(tftypes.String, ownUID)
	create := clusterCreate{
		r:        withMeta(&clusterResource{}, meta),
		observed: &clusterCreateObservation{uid: ownUID},
		resp:     resp,
	}
	if !create.allowClusterUID(ctx, createdAs{}, heldCluster{id: "late-cluster"}, true) || resp.State.Raw.IsNull() || resp.Diagnostics.HasError() {
		t.Fatalf("the canceled wait lost the row for the proven UID: %v", resp.Diagnostics)
	}
	requireAliasClaim(t, alias, resp.Private)
}

func TestStoppedCreateStillRefusesPeerDelete(t *testing.T) {
	t.Parallel()
	ctx, meta, alias := stoppedCreateAlias(t)
	if err := alias.root.WriteFile(path.Join(alias.dir, "delete-0-peer"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	private := memPrivate{}
	var diags diag.Diagnostics
	if meta.takeovers.takeForCreate(ctx, ownUID, private, &diags) {
		t.Fatal("the create reserved a UID that a peer is deleting")
	}
	if mark, _ := takenOverKey.get(ctx, private); mark != "" {
		t.Errorf("the refused create recorded a takeover mark %q", mark)
	}
}

func stoppedCreateAlias(t *testing.T) (context.Context, *Meta, aliasApply) {
	t.Helper()
	meta := &Meta{command: thisCommand(), Endpoint: t.TempDir(), takeovers: &takeovers{}}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), aliasApplyKey{}, meta))
	cancel()
	alias := aliasApplyFor(ctx, ownUID)
	if alias.root == nil {
		t.Skip("the test runner has no shared alias directory")
	}
	t.Cleanup(func() {
		if err := alias.root.RemoveAll(alias.dir); err != nil {
			t.Error(err)
		}
	})
	return ctx, meta, alias
}

func requireAliasClaim(t *testing.T, alias aliasApply, private privateState) {
	t.Helper()
	mark, _ := takenOverKey.get(t.Context(), private)
	if mark == "" {
		t.Fatal("no takeover was recorded in private state")
	}
	if _, err := alias.root.Stat(alias.marker(aliasClaim, mark)); err != nil {
		t.Fatalf("no matching alias reservation: %v", err)
	}
}
