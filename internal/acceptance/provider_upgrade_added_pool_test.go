package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v010Pools is a cluster that v0.1.0 made with its pools left out, beside one
// that nothing in the test may change.
type v010Pools struct {
	walkthroughDir

	cluster, other string
	otherBody      []byte
}

func (p *v010Pools) config(version, pools string) string {
	one := func(label, name, pools string) string {
		return fmt.Sprintf("resource %q %q {\n  id = %q\n  cluster_type = %q\n  node_pool = {\n%s\n  }\n}\n", clusterType, label, name, clusterTypeRef, pools)
	}
	return requirePrevious(version) + one("test", p.cluster, pools) + one("other", p.other, "")
}

func (p *v010Pools) write(version, pools string) {
	p.t.Helper()
	writeFile(p.t, filepath.Join(p.dir, "main.tf"), p.config(version, pools))
}

func (p *v010Pools) body(name string) []byte {
	p.t.Helper()
	status, body, err := readFake(clusterAPIPath(name))
	if err != nil || status != http.StatusOK {
		p.t.Fatalf("reading %s: %d %v", name, status, err)
	}
	return body
}

func (p *v010Pools) has(when string, nodes int) {
	p.t.Helper()
	counts, err := poolCounts(p.body(p.cluster))
	if err != nil || counts[accWorkerPool] != nodes {
		p.t.Errorf("%s: the pools are %v, want %d in %s: %v", when, counts, nodes, accWorkerPool, err)
	}
	if got := p.body(p.other); string(got) != string(p.otherBody) {
		p.t.Errorf("%s: the other cluster changed from\n%s\nto\n%s", when, p.otherBody, got)
	}
}

func (p *v010Pools) refused(when string, args []string, says ...string) {
	p.t.Helper()
	noWrites := clusterWrites(p.t, clusterAPIPath(p.cluster))
	out, err := p.try(append([]string{"apply", "-input=false"}, args...)...)
	if err == nil {
		p.t.Errorf("%s: the apply went through:\n%s", when, out)
	}
	mustSay(p.t, when, strings.Join(strings.Fields(strings.ReplaceAll(string(out), "│", " ")), " "), says...)
	noWrites(when)
}

func (p *v010Pools) resize(nodes int) {
	p.t.Helper()
	path := clusterAPIPath(p.cluster)
	if err := postFake(path+"/scale", fmt.Sprintf(`{"nodePools":[{"id":%q,"nodeCount":%d}]}`, accWorkerPool, nodes)); err != nil {
		p.t.Fatal(err)
	}
	awaitFakeState(p.t, path, "active")
}

func (p *v010Pools) finish(nodes int) {
	p.t.Helper()
	p.has("at the end", nodes)
	mustSay(p.t, "the plan at the end", p.run("plan", "-input=false"), "No changes.")
	p.run("destroy", "-auto-approve", "-input=false")
	for _, name := range []string{p.cluster, p.other} {
		if status, _, err := readFake(clusterAPIPath(name)); err != nil || status != http.StatusNotFound {
			p.t.Errorf("after the destroy %s answers %d: %v", name, status, err)
		}
	}
}

// The ClusterType gives the pool 2 nodes. v0.1.0 kept no count for it, so
// without a refresh only the state's total can tell whether it changed.
func TestAccCluster_UpgradeFromV010AddsAnExistingPoolWithoutRefresh(t *testing.T) {
	if os.Getenv("UPGRADE_TEST") == "" || os.Getenv("TF_ACC") == "" {
		t.Log("not run: UPGRADE_TEST=1 and TF_ACC=1 run the previous-release test")
		return
	}
	fakeOnly(t, countsServed)
	t.Setenv("TF_CLI_CONFIG_FILE", mirrorRelease(t, "0.1.0"))
	t.Setenv("TF_PLUGIN_CACHE_DIR", "")
	pool := func(n int) string { return fmt.Sprintf("    %q = { node_count = %d }", accWorkerPool, n) }
	noRefresh := []string{"-refresh=false", "-auto-approve"}
	for name, edit := range map[string]func(*v010Pools){
		"grow": func(p *v010Pools) {
			p.write(candidateVersion, pool(3))
			p.run("apply", "-refresh=false", "-auto-approve", "-input=false")
			p.finish(3)
		},
		"grow-saved": func(p *v010Pools) {
			p.write(candidateVersion, pool(3))
			p.run("plan", "-refresh=false", "-input=false", "-out=grow.plan")
			p.run("apply", "-input=false", "grow.plan")
			p.finish(3)
		},
		"resized": func(p *v010Pools) {
			p.write(candidateVersion, pool(5))
			p.run("plan", "-refresh=false", "-input=false", "-out=grow.plan")
			p.resize(4)
			p.refused("a plan older than the resize", []string{"grow.plan"}, "scale plan is stale", "Plan again once the cluster is `active`")
			p.has("after the refusal", 4)
			p.run("apply", "-auto-approve", "-input=false")
			p.finish(5)
		},
		"shrink-keep": func(p *v010Pools) {
			p.write(candidateVersion, pool(1))
			p.refused("a shrink", noRefresh, "has 2 nodes and the plan sets 1, which removes nodes", "To keep the nodes, set `node_count` to 2.")
			p.has("after the refusal", 2)
			p.write(candidateVersion, pool(2))
			p.run("apply", "-refresh=false", "-auto-approve", "-input=false")
			p.finish(2)
		},
		"shrink-remove": func(p *v010Pools) {
			p.write(candidateVersion, pool(1))
			p.refused("a shrink", noRefresh, "To remove them, plan again without `-refresh=false`")
			p.has("after the refusal", 2)
			p.run("plan", "-input=false", "-out=shrink.plan")
			p.run("apply", "-input=false", "shrink.plan")
			p.finish(1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := &v010Pools{walkthroughDir: walkthroughDir{t: t, name: t.Name(), dir: t.TempDir()}, cluster: "acc-prev-pool-" + name, other: "acc-prev-other-" + name}
			p.write("0.1.0", "")
			p.run("init", "-input=false")
			t.Cleanup(func() {
				if out, err := p.try("destroy", "-auto-approve", "-input=false"); err != nil {
					t.Errorf("destroy: %v\n%s", err, out)
				}
			})
			p.run("apply", "-auto-approve", "-input=false")
			p.otherBody = p.body(p.other)
			p.write(candidateVersion, "")
			p.run("init", "-upgrade", "-input=false")
			edit(p)
		})
	}
}
