package repocheck

import (
	"strings"
	"testing"
)

func TestWorkerPoolGuideMatchesApply(t *testing.T) {
	root := repoRoot(t)
	requirePageText(t, root, "docs/resources/kubernetes_cluster.md", "](../guides/worker-pool-metadata.md)")
	raw := requirePageText(t, root, "docs/guides/worker-pool-metadata.md")
	page := strings.Join(strings.Fields(raw), " ")
	for _, promise := range []string{
		"Removing the pool's entry from `node_pool` or the whole `node_pool` argument has the same effect. It clears the taints you set and leaves the labels as removing `labels` does.",
		"It checks them on its last read before the request. If another client changed one after the plan, apply refuses before sending",
		"If a read before or after the change omits the pool, apply fails",
		"The platform handles any change another client makes between that read and the request.",
		"Sets that equal the defaults need no write and can plan with the upgrade. Examples are `{}` and `[]` for a pool with no defaults.",
		"The platform API reports the whole pool set in `effective_taints`.",
		"It doesn't read the cluster's Node objects.",
		"For a replacement with another ClusterType or `id`, the plan checks the input as a create against its ClusterType.",
		"A new pool starts with the defaults from the first version on the upgrade path that lists it. Later steps keep those defaults.",
		"For a pool an upgrade adds, it allows only the defaults from the first version that lists the pool on the upgrade path.",
		"During an upgrade, a pool missing from a read counts as new only if the cluster's current ClusterType version doesn't list it.",
		"On a create, the plan knows the ClusterType version's defaults if it already knows the version. This requires that `cluster_type` names a version and no `create_token` or `adopt_uid` could take over an existing cluster.",
		"If another client changed them after the plan, apply refuses before sending anything.",
		"Apply checks them again against the route each step takes.",
		"Apply refuses that step before sending it.",
		"When you remove `taints` in the apply that upgrades, apply clears them before the upgrade against the sets the plan read.",
		"If the create stops at its timeout, state records the sets from the last read that proved the cluster reported them.",
		"If the upgrade stops before the step that adds the pool, state doesn't record the pool. The next plan adds it with the rest of the upgrade.",
		"If the cluster is still running an operation, apply waits for it to settle first, within the update timeout.",
		"If such a change is still running when apply starts, apply waits for it to settle before comparing the sets.",
		"After settlement, apply compares the saved base and intended sets even when the running operation appears to have made the change.",
		"Preflight, admission, and dispatch share one `timeouts.update` deadline.",
		"If apply resumes an unfinished create, the recovery wait uses `timeouts.create`.",
		"If the first preflight read already reports `active`, the update deadline starts before admission. It covers the remaining edit checks and dispatch.",
		"If an operation fails while apply is waiting under the update deadline, apply reads the failure events within that deadline.",
		"Apply compares the sets the plan shows the upgrade keeping with a settled read.",
		"Apply rechecks the kept sets on its last settled read before each upgrade request.",
		"If that read already shows the planned version, apply adopts the completed upgrade without sending another request. It leaves the platform's sets in place.",
		"If it still needs an upgrade request, apply refuses when this read omits a pool whose sets state records.",
	} {
		if !strings.Contains(page, promise) {
			t.Errorf("worker pool guide must say %q", promise)
		}
	}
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

func TestInstanceGroupGuideDistinguishesPoolPlanFromApply(t *testing.T) {
	page := requirePageText(t, repoRoot(t), "docs/guides/known-limitations.md")
	for _, timing := range []string{
		"Adding a pool the existing group lacks warns at plan and fails at apply for an in-place update.",
		"If the same change shrinks a pool Terraform already manages, the missing pool is an error at plan, including during destroy planning.",
	} {
		if !strings.Contains(strings.Join(strings.Fields(page), " "), timing) {
			t.Errorf("the limitations guide must say %q", timing)
		}
	}
}
