package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func adoptAfterUpgrade(t *testing.T, w walkthroughDir, id, uid, path, pool string, nodes int) {
	t.Helper()
	from := clusterType + ".walkthrough"
	to := fmt.Sprintf("%s[%q]", from, id)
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
	w.sameUID(to, uid)
	if writes := recorder.writesSince(0); len(writes) != 0 {
		t.Fatalf("adoption sent cluster writes: %v", writes)
	}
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
	w.appliesSaved("destroy", to, "delete", "-destroy")
	landscapeRead(t, path, http.StatusNotFound)
	t.Logf("destroyed: %s answers 404", path)
}

// The fake lets us exercise a lost backend separately. Only the original
// walkthrough state applies the destroy plan.
func checkUpgradeImport(t *testing.T, cluster upgradedClusterRow, uid, path, pool string, nodes int) {
	t.Helper()
	c := &cliRun{t: t, terraform: terraformForMigration(t), dir: t.TempDir(), rc: os.Getenv("TF_CLI_CONFIG_FILE")}
	p := &pipelineRun{
		cliRun: c, name: cluster.id, path: path, token: upgradeCreateToken,
		backend:  newPipelineStateBackend(t),
		recorder: newPipelineRecorder(t, os.Getenv(provider.EnvVar("ENDPOINT"))),
	}
	c.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	p.backend.attach(c, "/"+p.name)
	defer p.verifyBackend()
	p.writeModule(false)
	writeFile(t, filepath.Join(p.dir, "candidate_override.tf"), requirePrevious(candidateVersion))
	for key, value := range map[string]string{
		"TF_VAR_cluster_id":     cluster.id,
		"TF_VAR_region":         cluster.region,
		"TF_VAR_project":        cluster.project,
		"TF_VAR_cluster_type":   cluster.clusterType,
		"TF_VAR_display_name":   cluster.displayName,
		"TF_VAR_create_token":   p.token,
		"TF_VAR_adopt_only":     "true",
		"TF_VAR_create_timeout": "10m",
		"TF_VAR_node_pool":      string(mustJSON(t, map[string]map[string]int{pool: {"node_count": nodes}})),
	} {
		p.addEnv(key, value)
	}
	p.expect(0, "init", "-input=false")
	p.requireNoManagedState()
	_, plan := p.plan("fresh-state-adopt", 0)
	changes := pipelineManagedChanges(plan)
	if len(changes) != 1 || changes[0].Address != p.keyedAddress() || changes[0].Change.Importing == nil {
		t.Fatalf("fresh state did not plan to adopt %s", p.keyedAddress())
	}
	p.apply("fresh-state-adopt")
	p.checkState(uid, "active", true)
	p.planDestroy("destroy", uid)
	if writes := p.recorder.writesSince(0); len(writes) != 0 {
		t.Fatalf("fresh import sent cluster writes: %v", writes)
	}
	t.Logf("fresh state adopted the original UID %s without a cluster write", uid)
}
