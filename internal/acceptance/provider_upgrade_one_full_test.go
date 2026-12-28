package acceptance

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// partsOff is what full/ builds, with the names and cluster type of
// full-everything.
func (up upgradeRun) partsOff(everything tfvars) tfvars {
	off := everything
	off.Everything, off.Build = false, maps.Clone(up.vars("full").Build)
	if off.Build == nil {
		off.Build = map[string]bool{}
	}
	off.Build["own_project"] = false
	return off
}

// checkPartsOff runs the walkthrough for full/ up to the destroy. It keeps the
// cluster and leaves the directory configured for full-everything under the
// previous release.
func (up upgradeRun) checkPartsOff(t *testing.T, w walkthroughDir, everything tfvars, cover func(*tfjson.State), install func(string, string)) {
	t.Helper()
	passed := t.Run(testmatrix.UpgradePartsOff, func(t *testing.T) {
		w := w
		w.t = t
		_, applyErr := w.applyRecorded()
		if applyErr != nil {
			t.Fatal(applyErr)
		}
		if _, err := w.try("plan", "-detailed-exitcode", "-input=false", "-out=baseline.plan"); err != nil {
			t.Fatalf("%s doesn't plan empty on its own state, so an upgrade diff can't be told apart: %v", up.previous, err)
		}
		baseline := w.plan("baseline.plan")
		cover(baseline.PriorState)
		install(up.previous, candidateVersion)
		defer install(candidateVersion, up.previous)
		up.cleanUpgrade(t, w, "full", baseline, func(string, string) {})
	})
	made := upgradedCluster(t, w, w.fullClusterAddress())
	w.requireMade(made.path())
	shipped, err := os.ReadFile(filepath.Join(up.walkthrough, "full", "terraform.tfvars"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.dir, "terraform.tfvars"), string(shipped))
	w.fill(everything)
	if err := hardwareturn.FromEnv().Grow(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The other parts join the cluster. They mustn't replace it.
	w.run("plan", "-input=false", "-out=parts-on.plan")
	added := 0
	for _, rc := range w.plan("parts-on.plan").ResourceChanges {
		switch {
		case rc.Mode != tfjson.ManagedResourceMode || rc.Change.Actions.NoOp():
		case rc.Type == clusterType || rc.Change.Actions.Delete() || rc.Change.Actions.Replace():
			t.Fatalf("switching the other parts on plans %s %s", rc.Address, joinActions(rc.Change.Actions))
		case rc.Change.Actions.Create():
			added++
		}
	}
	if added == 0 {
		t.Fatal("switching the other parts on adds nothing")
	}
	t.Logf("%s passed = %t. The other parts add %d resources to cluster %s", testmatrix.UpgradePartsOff, passed, added, made.id)
}

// longerTimeouts replaces the 3 hours that full/ gives a create, an update, and
// a delete. On hardware one can take longer, and the run sets its own limit.
func longerTimeouts(config string) (string, error) {
	limit := realOr("ACC_REAL_PIPELINE_CREATE_TIMEOUT", "3h")
	for _, operation := range []string{"create", "update", "delete"} {
		config = strings.ReplaceAll(config, operation+` = "3h"`, fmt.Sprintf("%s = %q", operation, limit))
	}
	return config, nil
}

// nameEveryGroupPool gives full/'s instance group the default size of every pool
// it leaves out. v0.1.0 fails the create otherwise, once the platform reports
// those pools: "new element has appeared". The group gets the same hosts.
func nameEveryGroupPool(config string) (string, error) {
	group := strings.Index(config, fmt.Sprintf("resource %q \"this\"", instanceGroupType))
	if group < 0 {
		return "", errors.New("full/main.tf has no instance group")
	}
	const named = "  node_pool = {\n    (local.worker_pools[0].id) = {"
	at := strings.Index(config[group:], named)
	end := strings.Index(config[group+max(at, 0):], "\n  }\n")
	if at < 0 || end < 0 {
		return "", errors.New("full/main.tf's instance group no longer names its first worker pool alone")
	}
	at, end = group+at, group+at+end
	return config[:at] + "  node_pool = merge({\n    for p in local.node_pools : p.id => { size = coalesce(p.node_count_default, 0) }\n  }, {" +
		config[at+len("  node_pool = {"):end] + "\n  })\n" + config[end+len("\n  }\n"):], nil
}
