package repocheck

import (
	"strings"
	"testing"
)

// The cluster page's pool labels and taints promises match what the apply
// does: removing a pool's entry or the whole node_pool clears the taints it
// wrote, the saved-plan check runs on the last read before the request, a
// read that doesn't report a pool fails the apply, and during an upgrade
// counts as an added pool only when the bound version doesn't list it. An
// added pool takes the first version on the way that lists it, and sets equal
// to its defaults plan with the upgrade. A create that can claim a cluster or
// bind to a later version plans its sets unknown, a set an upgrade's plan
// shows kept that another client changed is refused, as is one the read
// before the upgrade leaves out, and effective_taints is the pool's set from
// the API, not read from Nodes. Removed taints are cleared before an upgrade
// as a change, an added pool's sets are checked against each step's route,
// a create stopped at its timeout records the sets it last read, and a pool
// stays out of state if the upgrade stops before the step that adds it.
// A change waits out an operation the cluster is still running, as does an
// upgrade's check of the sets it keeps. Both use the update deadline, and
// the upgrade rechecks the kept sets before each request it still needs.
func TestClusterPagePoolSetPromises(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/resources/kubernetes_cluster.md",
		"Removing the pool's entry from `node_pool`, or the whole `node_pool` argument, does the same for taints you set, "+
			"and leaves the pool's labels as removing `labels` does.",
		"checks them on its last read before the request",
		"If a read before or after the change doesn't report a pool it changes, apply fails instead of reporting success",
		"A change another client makes between that read and the request is left to the platform.",
		"Sets equal to those defaults, such as `{}` and `[]` for a pool with none, need no write and plan with the upgrade.",
		"The pool's whole set of taints as the platform's API reports it for the pool",
		"It isn't read from the cluster's Node objects.",
		"A replacement, for another ClusterType or another `id`, is checked as the create it is",
		"A pool that an upgrade adds takes the defaults of the first version on the way that lists it, and keeps them through the later steps.",
		"sets other than the defaults of the first version on the way that lists it.",
		"During an upgrade, a pool missing from a read counts as one the upgrade adds only when the cluster's current ClusterType version doesn't list it.",
		"On a create, it knows the ClusterType version's defaults when `cluster_type` names a version and no `create_token` could claim an existing cluster.",
		"If another client changed them after the plan, this check refuses before sending anything.",
		"Apply checks them again against the route each step takes",
		"apply refuses that step before sending it.",
		"Taints you removed in the apply that upgrades are a change, not a set the upgrade keeps: apply clears them before the upgrade, against the taints the plan read.",
		"When such a create stops at its timeout, state records them as the last read that proved the cluster reported them.",
		"If an upgrade stops before the step that adds a pool, as it does after that refusal, state doesn't record the pool, "+
			"and the next plan adds it with the rest of the upgrade.",
		"If the cluster is still running an operation, such as the same change sent by an apply that was interrupted, apply waits for it to settle first",
		"If such a change is still running when the apply starts, apply waits for it to settle before it compares the sets.",
		"It compares the saved base and the intended sets after settlement, even when the running operation appears to have already made the change.",
		"Preflight, admission, and dispatch share one `timeouts.update` deadline.",
		"If apply resumes an unfinished create, the recovery wait uses `timeouts.create`.",
		"If the first preflight read already reports `active`, the update deadline starts before admission and covers the remaining edit checks and dispatch.",
		"If an operation fails while apply is waiting under the update deadline, apply reads the failure events within that deadline.",
		"Apply compares the sets the plan shows the upgrade keeping with a settled read.",
		"Apply checks the kept sets again on its last settled read before each upgrade request.",
		"If that read already shows the planned version, apply adopts the completed upgrade without sending another request and leaves the platform's sets in place.",
		"If an upgrade request is still needed, apply also refuses when this read omits a pool whose sets state records.",
	)
	for _, old := range []string{
		"A pool that an upgrade adds takes its new ClusterType's defaults",
		"sets other than the new ClusterType's defaults",
		"or the ClusterType's defaults on a create.",
		"for the taints a pool's nodes have",
	} {
		if strings.Contains(page, old) {
			t.Errorf("the page still says %q", old)
		}
	}
}

// The guides agree with the cluster page that a pool's labels and taints are
// set on the cluster resource. The limitations guide lists what stays out of
// reach, the labels and taints on a node, and the upgrade guide names the
// pool's `labels` and `taints` as the way past an upgrade refused for a
// reserved key.
func TestGuidesSayPoolLabelsAndTaintsAreSettable(t *testing.T) {
	root := repoRoot(t)
	for name, texts := range map[string][2]string{
		"docs/guides/known-limitations.md": {
			"- Labels and taints on a node. The cluster resource sets each worker pool's",
			"You can't edit them on the cluster resource",
		},
		"docs/guides/cluster-type-upgrades.md": {
			"Set that pool's `labels` or `taints` in `node_pool`",
			"The provider cannot change pool labels or taints",
		},
	} {
		if page := requirePageText(t, root, name, texts[0]); strings.Contains(page, texts[1]) {
			t.Errorf("%s still says %q", name, texts[1])
		}
	}
}
