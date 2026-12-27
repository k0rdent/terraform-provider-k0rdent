package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// clusterClaim is a claim of an existing cluster by its create token: the
// cluster held, the configuration claiming it, and what the create observed.
type clusterClaim struct {
	r        *clusterResource
	h        heldCluster
	plan     clusterModel
	observed *clusterCreateObservation
}

func (cc clusterClaim) confirmInputs(ctx context.Context, c cluster.Observation, ds *diag.Diagnostics) bool {
	r, h, plan, claim := cc.r, cc.h, cc.plan, cc.observed
	sshAccess := claim.sshAccess
	bound := deref(c.ClusterType)
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), bound, k0rdent.ClusterState(stateString(c.State)))
	if bound == "" || change == refReplace {
		refuseClaimInput(ds, nameCluster, nameClusterType, "The platform's ClusterType binding is missing or belongs to a different ClusterType.")
		return false
	}
	if unequal := claimAccessLeftOut(c, plan); unequal != "" {
		refuseClaimAccess(ds, h, unequal)
		return false
	}
	unequal := cc.unequalPools(ctx, c, ds)
	if ds.HasError() {
		return false
	}
	if unequal != "" {
		claimed := claimedObject{nameCluster, ResourceName(clusterResourceSuffix), h.id, scopedImportID(h.target)(h.id)}
		claimed.refuseUnasked(ds, path.Root(nameNodePool), unequal)
		return false
	}
	got, err := r.meta.sshAccessScope().Client.ListClusterSshAccess(ctx, h.target.region, h.target.project, h.id)
	switch answer, _ := errors.AsType[*k0rdent.APIError](err); {
	case sshAccessRouteMissing(err):
		refuseClaimAccess(ds, h, fmt.Sprintf("its `%s` can't be read back to compare: the SSH access listing answered "+
			"HTTP %d, so this platform can't show which users reach its nodes. On a platform without the SSH access "+
			"listing, an interrupted cluster create is recovered by import", nameSSHAccess, answer.StatusCode))
		return false
	case err == nil && len(derefOrNil(sshAccess)) == 0 && len(got) > 0:
		refuseClaimAccess(ds, h, fmt.Sprintf("it has SSH users, and this configuration leaves `%s` out or empty, which asks for none", nameSSHAccess))
		return false
	case err != nil || sshAccess != nil && !r.claimSSHMatches(ctx, got, *sshAccess):
		refuseClaimInput(ds, nameCluster, nameSSHAccess, "The requested SSH users or keys differ from the platform's, or the platform could not verify them.")
		return false
	}
	claim.verifiedSSH = &got
	return true
}

// unequalPools says how c's node pools differ from the ones this
// configuration's create would have made, or returns "". The platform makes
// a pool the create left out at the default count of the ClusterType version
// it bound, so that version decides, not the current one. A pinned
// configuration makes such pools only on its own version.
func (cc clusterClaim) unequalPools(ctx context.Context, c cluster.Observation, ds *diag.Diagnostics) string {
	const differ = "its `node_pool` IDs or counts differ from this configuration"
	named, d := clusterPoolSizes(ctx, cc.plan.NodePool)
	ds.Append(d...)
	unnamed := c.SettledSizes().ByID
	for id, count := range named {
		if live, found := unnamed[id]; !found || live != count {
			return differ
		}
		delete(unnamed, id)
	}
	if len(unnamed) == 0 {
		return ""
	}
	bound := deref(c.ClusterType)
	if clusterTypeRefEquivalent(cc.plan.ClusterType.ValueString(), bound) == refMismatch {
		return differ
	}
	catalog, read := readPoolCatalog(ctx, cc.r.meta, types.StringValue(cc.h.target.region), types.StringValue(bound))
	if !read || catalog.pin == "" {
		return fmt.Sprintf("this configuration's `node_pool` leaves out its pools %s, and the ClusterType version it's bound to "+
			"couldn't be read to check their default counts", quoteEach(sortedKeys(unnamed)))
	}
	for _, pool := range catalog.snapshot.NodePools {
		if count, found := unnamed[pool.Id]; found && pool.NodeCountDefault != nil && int64(*pool.NodeCountDefault) == count {
			delete(unnamed, pool.Id)
		}
	}
	if len(unnamed) != 0 {
		return differ
	}
	return ""
}

// A create that leaves security groups or a storage ceiling out asks for
// none, so a cluster carrying either wasn't made by this configuration's
// create. Settings the configuration sets are reconciled after the claim.
func claimAccessLeftOut(c cluster.Observation, plan clusterModel) string {
	groups := plan.SecurityGroups
	if (groups.IsNull() || groups.IsUnknown() || len(groups.Elements()) == 0) && len(c.SecurityGroups) > 0 {
		return fmt.Sprintf("it has security groups, and this configuration leaves `%s` out or empty, which asks for none", nameSecurityGroups)
	}
	ceiling := plan.StorageCeilingGiB
	if (ceiling.IsNull() || ceiling.IsUnknown()) && c.Storage != nil {
		return fmt.Sprintf("it has a storage ceiling, and this configuration leaves `%s` out, which asks for none", nameStorageCeiling)
	}
	return ""
}

// refuseClaimAccess refuses a token match whose access settings this
// configuration didn't ask for. A create token is a tag anyone who can tag
// objects in the project can copy, so it isn't proof on its own.
func refuseClaimAccess(ds *diag.Diagnostics, h heldCluster, unequal string) {
	o := claimedObject{kind: nameCluster, id: h.id, resourceName: ResourceName(clusterResourceSuffix),
		importID: scopedImportID(h.target)(h.id)}
	ds.AddError(o.refusalSummary(), o.refusalDetail(unequal,
		"the access settings this configuration leaves to the platform read back as none"))
}

func (r *clusterResource) claimSSHMatches(ctx context.Context, got, want []k0rdent.SshUser) bool {
	if len(got) != len(want) {
		return false
	}
	users := make(map[string]k0rdent.SshUser, len(want))
	for _, user := range got {
		users[user.Username] = user
	}
	for _, user := range want {
		actual, ok := users[user.Username]
		if !ok || !r.claimSSHUserMatches(ctx, user, actual) {
			return false
		}
	}
	return true
}

func (r *clusterResource) claimSSHUserMatches(ctx context.Context, want, have k0rdent.SshUser) bool {
	if deref(want.Sudo) != deref(have.Sudo) || deref(want.DisplayName) != deref(have.DisplayName) {
		return false
	}
	if want.SshPublicKeys == nil {
		return slices.Equal(derefOrNil(want.SshPublicKeyCredentials), derefOrNil(have.SshPublicKeyCredentials))
	}
	fps := fingerprintList(derefOrNil(have.SshPublicKeys))
	if have.SshPublicKeys == nil {
		var why string
		fps, _, why = readFingerprints(ctx, r.meta, derefOrNil(have.SshPublicKeyCredentials))
		if why != "" {
			return false
		}
	}
	return sameFingerprints(fingerprintList(*want.SshPublicKeys), fps)
}
