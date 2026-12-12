package provider

import (
	"go/types"
	"testing"
)

// TestTheReplacementGuardCannotReachTheUpgradeClassifier covers the cluster's
// replacement guard. The guard decides a destructive `cluster_type` change by
// the ClusterType's identity alone, so a change to how an upgrade is routed or
// refused can't add or drop a replacement. Reading the type-checked source,
// none of guardReplacement and the probe it calls, the cluster's tenantState,
// or any replacement modifier the cluster's Schema builds (which the probe
// runs) reaches classifyRefChange. The cluster's ModifyPlan isn't a root: it
// calls the classifier, and the guard reads what it plans.
// TestTheClusterPlanCannotReplaceOnAnUpgradeRoute covers it.
func TestTheReplacementGuardCannotReachTheUpgradeClassifier(t *testing.T) {
	c := checkedProvider(t)
	mentions := mentionGraph(c)
	schema, _, _ := types.LookupFieldOrMethod(types.NewPointer(mustLookup(t, c, "clusterResource").Type()), true, c.pkg, "Schema")
	if schema == nil {
		t.Fatal("found no (*clusterResource).Schema, so this test is reading the wrong source")
	}
	// Who first reached each function, so an offender's path can be named.
	via := forwardFrom(mentions, mustLookup(t, c, "guardReplacement"), mustLookup(t, c, "clusterTenantState"), schema)

	if !hasKey(via, mustLookup(t, c, "destructiveTypeChange")) {
		t.Fatal("the guard doesn't reach destructiveTypeChange, so this test is reading the wrong graph")
	}
	if classifier := mustLookup(t, c, "classifyRefChange"); hasKey(via, classifier) {
		t.Errorf("the replacement guard reaches the upgrade classifier, so routing an upgrade can change "+
			"what the guard refuses: %s", pathTo(via, classifier))
	}
}
