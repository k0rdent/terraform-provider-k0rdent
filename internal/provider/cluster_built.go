package provider

import "context"

// builtClusterKey holds the UID of a cluster that was once `active`. It's written
// when state is saved without that `active`, because the platform reports no
// earlier state.
var builtClusterKey = privateKey[string]{"cluster_built", "that the cluster was built"}

func markedBuilt(ctx context.Context, private privateState, uid string) bool {
	built, ok := builtClusterKey.get(ctx, private)
	return ok && uid != "" && built == uid
}
