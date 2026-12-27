package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func adoptAfterUpgrade(t *testing.T, cluster upgradedClusterRow, uid, path, pool string, nodes int) {
	t.Helper()
	c := &cliRun{t: t, terraform: terraformForMigration(t), dir: t.TempDir(), rc: os.Getenv("TF_CLI_CONFIG_FILE")}
	p := &pipelineRun{
		cliRun: c, name: cluster.id, path: path, token: upgradeCreateToken,
		backend:  newPipelineStateBackend(t),
		recorder: newPipelineRecorder(t, os.Getenv(provider.EnvVar("ENDPOINT"))),
	}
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
	collection := strings.TrimSuffix(path, "/"+cluster.id)
	for _, write := range p.recorder.snapshot() {
		if (write.path == collection || strings.HasPrefix(write.path, collection+"/")) &&
			slices.Contains([]string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete}, write.method) {
			t.Fatalf("fresh-state adoption sent a cluster write: %v", write)
		}
	}
	t.Logf("fresh state adopted the original UID %s without a cluster write", uid)
	p.planDestroy("destroy", uid)
	p.apply("destroy")
	p.requireNoManagedState()
	landscapeRead(t, path, http.StatusNotFound)
	t.Logf("destroyed: %s answers 404", path)
}
