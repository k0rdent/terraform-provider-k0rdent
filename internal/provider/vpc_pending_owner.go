package provider

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func (m *Meta) notePendingVPCOwner(ctx context.Context, target clusterTarget) {
	m.caches.pendingVPCOwners.Store(target, struct{}{})
	if root, marker := m.pendingVPCOwnerMarker(ctx, target); root != nil {
		if err := root.Mkdir(marker, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			tflog.Debug(ctx, "could not publish a pending VPC owner")
		}
	}
}

func (m *Meta) pendingVPCOwner(ctx context.Context, target clusterTarget) bool {
	if m.localPendingVPCOwner(target) {
		return true
	}
	root, marker := m.pendingVPCOwnerMarker(ctx, target)
	if root == nil {
		return false
	}
	_, err := fs.Stat(root.FS(), marker)
	return err == nil
}

func (m *Meta) localPendingVPCOwner(target clusterTarget) bool {
	_, pending := m.caches.pendingVPCOwners.Load(target)
	return pending
}

// Provider aliases plan in separate processes. Share only the fact that an
// owner could create a VPC in this scope. Dependencies and the ID assigned
// to a VPC at creation are unavailable to the provider during planning.
func (m *Meta) pendingVPCOwnerMarker(ctx context.Context, target clusterTarget) (*os.Root, string) {
	if ctx.Value(aliasPlanKey{}) == nil || m.command == "" {
		return nil, ""
	}
	root, dir := m.aliasObject(aliasDigest(target.region, target.project), "vpc-owner")
	return root, path.Join(dir, "pending")
}
