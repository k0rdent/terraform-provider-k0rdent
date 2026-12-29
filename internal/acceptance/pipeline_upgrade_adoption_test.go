package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// moveAfterUpgrade adopts the cluster at a keyed address in the original state.
// The returned directory sends its requests through the returned recorder.
func moveAfterUpgrade(t *testing.T, w walkthroughDir, cluster madeByPrevious) (walkthroughDir, *pipelineRecorder, string) {
	t.Helper()
	from := cluster.addr
	to := fmt.Sprintf("%s[%q]", from, cluster.id)
	w.edit("main.tf", func(s string) (string, error) {
		header := fmt.Sprintf("resource %q \"walkthrough\" {", clusterType)
		s, err := replaceOnce(header, header+"\n  for_each = toset([local.name])\n  adopt_only = true")(s)
		s = strings.ReplaceAll(s, from+".", to+".")
		return s + fmt.Sprintf("\nmoved {\n  from = %s\n  to = %s\n}\n", from, to), err
	})
	endpointKey := provider.EnvVar("ENDPOINT")
	recorder := newPipelineRecorder(t, os.Getenv(endpointKey))
	w.env = append(slices.Clip(w.env), endpointKey+"="+recorder.endpoint)
	w.run("plan", "-input=false", "-out=adopt.plan")
	changes := pipelineManagedChanges(w.plan("adopt.plan"))
	if len(changes) != 1 || changes[0].PreviousAddress != from || changes[0].Address != to ||
		changes[0].Change.Importing != nil || !changes[0].Change.Actions.Update() {
		t.Fatalf("expected one in-place move from %s to %s without import, got %+v", from, to, changes)
	}
	w.run("apply", "-input=false", "adopt.plan")
	w.sameUID(to, cluster.madeUID)
	if writes := recorder.writesSince(0); len(writes) != 0 {
		t.Fatalf("adoption sent cluster writes: %v", writes)
	}
	return w, recorder, to
}

func adoptAfterUpgrade(t *testing.T, w walkthroughDir, cluster madeByPrevious) {
	t.Helper()
	w, recorder, to := adoptMovedAfterUpgrade(t, w, cluster)
	start := recorder.mark()
	w.appliesSaved("destroy", to, "delete", "-destroy")
	landscapeCluster(t, cluster.path, recorder).confirmDestroyed(cluster.madeUID, start)
	t.Logf("destroyed: the apply saw %s gone", cluster.path)
}

// adoptMovedAfterUpgrade is adoptAfterUpgrade up to the destroy.
func adoptMovedAfterUpgrade(t *testing.T, w walkthroughDir, cluster madeByPrevious) (walkthroughDir, *pipelineRecorder, string) {
	t.Helper()
	uid, path, pool, nodes := cluster.madeUID, cluster.path, cluster.pool, cluster.sizes[cluster.pool]
	w, recorder, to := moveAfterUpgrade(t, w, cluster)
	if nodes == 0 && provider.EmptyPoolScaleAffected(getenv(w.env, provider.EnvVar("API_VERSION"))) {
		w.edit("main.tf", replaceOnce("adopt_only = true", "adopt_only = false"))
		w.edit("main.tf", replaceOnce(walkthroughPoolCount, walkthroughPoolCount+" + 1"))
		c := &cliRun{t: t, terraform: terraformForMigration(t), dir: w.dir,
			env: slices.Clone(w.env), rc: getenv(w.env, "TF_CLI_CONFIG_FILE")}
		checkUpgradeRefusal(t, c, path, pool, uid)
		w.sameUID(to, uid)
		if writes := recorder.writesSince(0); len(writes) != 0 {
			t.Fatalf("adoption or refused resize sent cluster writes: %v", writes)
		}
		w.edit("main.tf", replaceOnce(walkthroughPoolCount+" + 1", walkthroughPoolCount))
	}
	return w, recorder, to
}

// adoptWithoutState adopts the cluster from an empty directory and an empty
// backend, as a pipeline whose state is gone does, and saves a destroy plan. It
// sends no cluster write. The caller decides which state applies the destroy.
func adoptWithoutState(t *testing.T, cluster madeByPrevious) *pipelineRun {
	t.Helper()
	uid, path, pool, nodes := cluster.madeUID, cluster.path, cluster.pool, cluster.sizes[cluster.pool]
	c := &cliRun{t: t, terraform: terraformForMigration(t), dir: t.TempDir(), rc: os.Getenv("TF_CLI_CONFIG_FILE")}
	p := landscapeCluster(t, path, newPipelineRecorder(t, os.Getenv(provider.EnvVar("ENDPOINT"))))
	p.cliRun, p.name, p.token, p.backend = c, cluster.id, upgradeCreateToken, newPipelineStateBackend(t)
	c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	p.backend.attach(c, "/"+p.name)
	defer p.verifyBackend()
	p.writeModule()
	writeFile(t, filepath.Join(p.dir, "candidate_override.tf"), requirePrevious(candidateVersion))
	for key, value := range map[string]string{
		"TF_VAR_cluster_id":     cluster.id,
		"TF_VAR_region":         cluster.region,
		"TF_VAR_project":        cluster.project,
		"TF_VAR_cluster_type":   cluster.clusterType,
		"TF_VAR_display_name":   cluster.displayName,
		"TF_VAR_create_token":   p.token,
		"TF_VAR_adopt_only":     "true",
		"TF_VAR_create_timeout": realOr("ACC_REAL_PIPELINE_CREATE_TIMEOUT", "10m"),
		"TF_VAR_node_pool":      string(mustJSON(t, map[string]map[string]int{pool: {"node_count": nodes}})),
	} {
		p.addEnv(key, value)
	}
	p.expect(0, "init", "-input=false")
	p.adoptIntoEmptyState(uid)
	p.planDestroy("destroy", uid)
	if writes := p.recorder.writesSince(0); len(writes) != 0 {
		t.Fatalf("the adoption from a fresh state sent cluster writes: %v", writes)
	}
	t.Logf("fresh state adopted the original UID %s without a cluster write", uid)
	return p
}
