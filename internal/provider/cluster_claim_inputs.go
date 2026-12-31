package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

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

// confirmInputs compares the cluster settings the platform can't change. It
// checks ClusterType and, when configured, the SSH users.
func (cc clusterClaim) confirmInputs(ctx context.Context, c cluster.Observation, ds *diag.Diagnostics) bool {
	r, h, plan, claim := cc.r, cc.h, cc.plan, cc.observed
	bound := deref(c.ClusterType)
	change, _ := classifyRefChange(plan.ClusterType.ValueString(), bound, k0rdent.ClusterState(stateString(c.State)))
	if bound == "" || change == refReplace {
		refuseClaimInput(ds, nameCluster, path.Root(nameClusterType), "The platform's ClusterType binding is missing or belongs to a different ClusterType.")
		return false
	}
	if plan.SSHAccess.IsNull() {
		return true
	}
	got, err := r.meta.sshAccessScope().Client.ListClusterSshAccess(ctx, h.target.region, h.target.project, h.id)
	same, compared := false, false
	if err == nil {
		same, compared = r.claimSSHMatches(ctx, got, derefOrNil(claim.sshAccess))
	}
	switch {
	case sshAccessRouteMissing(err):
		cc.warnUncomparedUsers(ds)
		return true
	case !same && (compared || !claim.mayHaveLanded):
		refuseClaimInput(ds, nameCluster, path.Root(nameSSHAccess), "The requested SSH users or keys differ from the platform's, or the platform could not verify them.")
		return false
	}
	claim.verifiedSSH = &got
	return true
}

// warnUncomparedUsers warns only once per takeover even though the provider
// compares users before each write.
func (cc clusterClaim) warnUncomparedUsers(ds *diag.Diagnostics) {
	if cc.observed.warnedUsers {
		return
	}
	cc.observed.warnedUsers = true
	ds.AddAttributeWarning(path.Root(nameSSHAccess), "Could not compare the cluster's SSH users",
		fmt.Sprintf("This platform has no list of a cluster's SSH users, so the provider can't tell if cluster %q has the ones in `%s`. "+
			"State records the configured ones, as it does after a create. If you changed `%s` since the first apply, the nodes still have the earlier users.",
			cc.h.id, nameSSHAccess, nameSSHAccess))
}

// claimSSHMatches reports whether the users are the same, and whether they
// could be compared. Reading a key's fingerprint takes a permission of its own.
func (r *clusterResource) claimSSHMatches(ctx context.Context, got, want []k0rdent.SshUser) (same, compared bool) {
	if len(got) != len(want) {
		return false, true
	}
	users := make(map[string]k0rdent.SshUser, len(want))
	for _, user := range got {
		users[user.Username] = user
	}
	for _, user := range want {
		actual, ok := users[user.Username]
		if !ok {
			return false, true
		}
		if same, compared := r.claimSSHUserMatches(ctx, user, actual); !same {
			return false, compared
		}
	}
	return true, true
}

func (r *clusterResource) claimSSHUserMatches(ctx context.Context, want, have k0rdent.SshUser) (same, compared bool) {
	if want.Sudo != nil && *want.Sudo != deref(have.Sudo) ||
		want.DisplayName != nil && *want.DisplayName != deref(have.DisplayName) {
		return false, true
	}
	if want.SshPublicKeys == nil {
		return slices.Equal(derefOrNil(want.SshPublicKeyCredentials), derefOrNil(have.SshPublicKeyCredentials)), true
	}
	fps := fingerprintList(derefOrNil(have.SshPublicKeys))
	if have.SshPublicKeys == nil {
		var why string
		fps, _, why = readFingerprints(ctx, r.meta, derefOrNil(have.SshPublicKeyCredentials))
		if why != "" {
			return false, false
		}
	}
	return sameFingerprints(fingerprintList(*want.SshPublicKeys), fps), true
}
