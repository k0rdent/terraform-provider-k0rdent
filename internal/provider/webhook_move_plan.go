package provider

import (
	"context"
	"errors"
	"io/fs"
	slashpath "path"
	"strings"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

const webhookMovePlanKind = webhookSubscriptionResourceSuffix + "-move"

// The old row can plan its removal before Core refreshes the new row.
// Record the plans by takeover mark so the delete can see the new row after
// planning finishes, even when Core uses a separate process for apply.
func (m *Meta) recordWebhookTakeoverPlan(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest, resp *tfprotov6.PlanResourceChangeResponse) {
	if m == nil || m.command == "" || req.TypeName != ResourceName(webhookSubscriptionResourceSuffix) {
		return
	}
	private := rawPrivate(resp.PlannedPrivate)
	mark, _ := takenOverKey.get(ctx, private)
	uid := heldUID(ctx, private)
	if mark == "" || uid == "" {
		return
	}
	report := aliasKeeps
	if isNull(req.PriorState) || isNull(resp.PlannedState) || len(resp.RequiresReplace) != 0 {
		report = aliasDrops
	}
	root, dir := m.aliasObject(uid, webhookMovePlanKind)
	stampAliasFact(root, dir, report, "", aliasDigest(mark))
}

// A planned keep of a different row can only retire the old row from state.
// A later delete or replacement of the keeper takes precedence over its keep.
func (m *Meta) webhookTakeoverKept(ctx context.Context, uid, mark string) bool {
	if ctx.Value(aliasApplyKey{}) == nil || m.command == "" {
		return false
	}
	root, dir := m.aliasObject(uid, webhookMovePlanKind)
	if root == nil {
		return false
	}
	facts, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return false
	}
	own := aliasDigest(mark)
	for _, fact := range facts {
		other, kept := strings.CutPrefix(fact.Name(), string(aliasKeeps)+"--")
		if !kept || other == own {
			continue
		}
		if _, err := root.Stat(slashpath.Join(dir, string(aliasDrops)+"--"+other)); errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}
