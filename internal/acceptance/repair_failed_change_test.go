package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// These internal/k0rdent/fake markers cause one change to fail. The object
// records the change without applying it. The next accepted write retries the
// change.
const (
	renderFailsOnce    = "fake-render-fails-once"
	expansionFailsOnce = "fake-expansion-fails-once"
	revokeFailsOnce    = "fake-revoke-fails-once"
)

const repairPlanned = "The last change to the "

func projectAPIPath(rest string) string {
	return "/v1/regions/" + accRegion + "/projects/" + accProject + rest
}

// step runs one command and requires its exit code and, when set, some output.
func (c *cliRun) step(what string, want int, says string, args ...string) {
	c.t.Helper()
	out, code := c.runCode(args...)
	if code != want || !strings.Contains(strings.Join(strings.Fields(strings.ReplaceAll(out, "│", "")), " "), says) {
		c.t.Fatalf("%s: terraform %v exited %d, want %d and %q:\n%s", what, args, code, want, says, out)
	}
}

// repairCase forces one change to fail. Each case tests a plain apply, a
// different change, or no repair before destroying all resources.
type repairCase struct {
	before, broken string
	other          string // a further change
	fails          string // what the failed apply says
	gone           []string
}

func (r repairCase) run(t *testing.T) {
	t.Helper()
	for _, next := range []string{"same", "other", "destroy"} {
		t.Run(next, func(t *testing.T) {
			named := func(config string) string { return strings.ReplaceAll(config, "NAME", next) }
			c := newCLIRun(t)
			c.write(formatHCL(named(r.before)))
			c.must("apply", "-auto-approve")
			c.write(formatHCL(named(r.broken)))
			c.step("the change that fails", 1, r.fails, "apply", "-auto-approve")
			switch next {
			case "same":
				c.step("plan after the failure", 2, repairPlanned, "plan", "-detailed-exitcode")
				c.step("apply the same configuration", 0, "", "apply", "-auto-approve")
				c.step("plan after the repair", 0, "No changes", "plan", "-detailed-exitcode")
			case "other":
				c.write(formatHCL(named(r.other)))
				c.step("apply another change", 0, "", "apply", "-auto-approve")
				c.step("plan after the other change", 0, "No changes", "plan", "-detailed-exitcode")
			}
			c.step("destroy", 0, "", "destroy", "-auto-approve")
			for _, path := range r.gone {
				path = named(path)
				status, _, err := readFake(path)
				if err != nil || status != http.StatusNotFound {
					t.Errorf("after the destroy %s answers %d %v, want 404", path, status, err)
				}
			}
		})
	}
}

func ruledGroupConfig(id, port string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id = %q
  ingress {
    action                 = "permit"
    protocol               = "tcp"
    source_prefix          = "10.0.0.0/8"
    destination_prefix     = "10.0.0.0/8"
    destination_port_range = %q
  }
}
`, securityGroupType, id, port)
}

func TestAccRepair_SecurityGroupRules(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const id = "rep-sg-NAME-" + renderFailsOnce
	repairCase{
		before: ruledGroupConfig(id, "22"), broken: ruledGroupConfig(id, "443"), other: ruledGroupConfig(id, "8443"),
		fails: "failed", gone: []string{projectAPIPath("/networking/security-groups/" + id)},
	}.run(t)
}

// boundVPCConfig binds a VPC to its own group and, when marked, to one whose
// first binding fails to render.
func boundVPCConfig(cluster string, marked bool) string {
	config := vpcBindingConfig(cluster, cluster+"-sg", true) +
		fmt.Sprintf("\nresource %q \"marked\" {\n  id = %q\n}\n", securityGroupType, cluster+"-"+renderFailsOnce)
	if marked {
		config = strings.Replace(config, "security_groups = [", "security_groups = ["+securityGroupType+".marked.id, ", 1)
	}
	return config
}

func TestAccRepair_VPCBinding(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const cluster = "rep-bind-NAME"
	repairCase{
		before: boundVPCConfig(cluster, false), broken: boundVPCConfig(cluster, true), other: boundVPCConfig(cluster, false),
		fails: "render did not land", gone: []string{clusterAPIPath(cluster)},
	}.run(t)
}

func TestAccRepair_ClusterSecurityGroups(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const cluster = "rep-cl-NAME"
	marked := func(groups string) string {
		config := clusterGroupsConfig(cluster, clusterTypeRef, groups)
		return strings.Replace(config, cluster+"-sg-b", "NAME-b-"+renderFailsOnce, 1)
	}
	onlyA := fmt.Sprintf("[%s.a.id]", securityGroupType)
	repairCase{
		before: marked(onlyA), broken: marked(groupsBA), other: strings.Replace(marked(onlyA), "  cluster_type", "  display_name = \"renamed\"\n  cluster_type", 1),
		fails: "render did not land", gone: []string{clusterAPIPath(cluster)},
	}.run(t)
}

func TestAccRepair_FileStoreExpansion(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const name = "rep-grow-NAME"
	repairCase{
		before: fileStoreConfig(name, expansionFailsOnce, 512, oneConsumer),
		broken: fileStoreConfig(name, expansionFailsOnce, 1024, oneConsumer),
		other:  fileStoreConfig(name, "renamed", 1536, twoConsumers),
		fails:  "STORAGE_ERROR", gone: []string{projectAPIPath("/storage/file-stores/" + name)},
	}.run(t)
}

func TestAccRepair_FileStoreRevoke(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const name = "rep-revoke-NAME"
	repairCase{
		before: fileStoreConfig(name, revokeFailsOnce, 512, twoConsumers),
		broken: fileStoreConfig(name, revokeFailsOnce, 512, oneConsumer),
		other:  fileStoreConfig(name, "renamed", 512, oneConsumer),
		fails:  "STORAGE_ERROR", gone: []string{projectAPIPath("/storage/file-stores/" + name)},
	}.run(t)
}

// TestAccRepair_FileStoreChangesWhileThePlatformRepairsAGrant checks a store
// edit during grant repair after a group grows. The store stays busy until the
// repair finishes and changes its etag.
func TestAccRepair_FileStoreChangesWhileThePlatformRepairsAGrant(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	const store, group = "rep-sweep", "rep-sweep-group"
	grown := strings.Replace(groupStoreConfig(store, group, 3), "capacity_gib = 512", "capacity_gib = 1024", 1)
	c := newCLIRun(t)
	c.write(formatHCL(groupStoreConfig(store, group, 2)))
	c.must("apply", "-auto-approve")
	c.write(formatHCL(grown))
	c.step("grow the group and the store together", 0, "", "apply", "-auto-approve")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.write(formatHCL(strings.Replace(groupStoreConfig(store, group, 4), "capacity_gib = 512", "capacity_gib = 1024", 1)))
	c.must("apply", "-auto-approve", "-target="+instanceGroupType+".test")
	c.step("destroy while the grant is repaired", 0, "", "destroy", "-auto-approve", "-refresh=false")
}

// TestAccRepair_SavedFileStorePlanOverAMovedEtag checks that apply
// distinguishes an etag change caused by grant repair from a conflicting edit
// after planning.
func TestAccRepair_SavedFileStorePlanOverAMovedEtag(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake repairs a grant within a few reads")
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%t", edited), func(t *testing.T) {
			store := fmt.Sprintf("rep-etag-%t", edited)
			path := projectAPIPath("/storage/file-stores/" + store)
			config := groupStoreConfig(store, store+"-group", 1)
			c := newCLIRun(t)
			c.write(formatHCL(config))
			c.must("apply", "-auto-approve")
			c.write(formatHCL(strings.Replace(config, "capacity_gib = 512", "capacity_gib = 1024", 1)))
			c.must("plan", "-out="+filepath.Join(c.dir, "bigger"), "-target="+fileStoreType+".test")
			before := fakeEtag(t, path)
			if edited {
				if err := patchFake(path, `{"description":"edited elsewhere"}`); err != nil {
					t.Fatal(err)
				}
			} else if err := postFake(projectAPIPath("/compute/instance-groups/"+store+"-group/scale"),
				fmt.Sprintf(`{"nodePools":[{"nodePool":%q,"size":2}]}`, accWorkerPool)); err != nil {
				t.Fatal(err)
			}
			for range 200 {
				if _, _, err := readFake(projectAPIPath("/compute/instance-groups/" + store + "-group")); err != nil {
					t.Fatal(err)
				}
				if fakeEtag(t, path) != before {
					break
				}
			}
			if fakeEtag(t, path) == before {
				t.Fatal("the store's etag never moved")
			}
			if edited {
				c.step("apply over another edit", 1, "changed by something else", "apply", filepath.Join(c.dir, "bigger"))
			} else {
				c.step("apply over the platform's repair", 0, "", "apply", filepath.Join(c.dir, "bigger"))
				c.write(formatHCL(strings.Replace(groupStoreConfig(store, store+"-group", 2), "capacity_gib = 512", "capacity_gib = 1024", 1)))
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			}
			c.must("destroy", "-auto-approve")
		})
	}
}

func fakeEtag(t *testing.T, path string) string {
	t.Helper()
	status, body, err := readFake(path)
	var got struct{ Etag string }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &got) != nil {
		t.Fatalf("reading %s: %d %s %v", path, status, body, err)
	}
	return got.Etag
}

// busyObject modifies read responses for one object after the test enables it.
type busyObject struct {
	path  string // the object, whose writes are counted too
	armed atomic.Bool
	left  atomic.Int32 // busy reads still to serve
	early atomic.Int32 // writes that came before those reads ran out
	wrote atomic.Int32
	busy  func(row map[string]any)
	uid   string // when set, every read after arming names this UID instead
}

func (b *busyObject) proxy(t *testing.T, c *cliRun) {
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		return editClusterRead(resp, b.path, func(row map[string]any) int {
			switch {
			case !b.armed.Load():
			case b.uid != "":
				row["uid"] = b.uid
			case b.left.Add(-1) >= 0:
				b.busy(row)
			}
			return http.StatusOK
		})
	}, func(_ http.ResponseWriter, req *http.Request) bool {
		if b.armed.Load() && req.Method != http.MethodGet && strings.HasPrefix(req.URL.Path, b.path) {
			b.wrote.Add(1)
			if b.left.Load() > 0 {
				b.early.Add(1)
			}
		}
		return false
	})
}

type guardedWrite struct {
	name           string
	before, broken string
	path           string // empty for the VPC the cluster makes
	busy           func(map[string]any)
}

func updatingRow(row map[string]any) {
	row["state"] = "updating"
	delete(row, "statusReason")
	delete(row, "stateMessage")
}

func guardedWrites(t *testing.T, prefix string) []guardedWrite {
	t.Helper()
	group := prefix + "-" + renderFailsOnce
	groupPath := projectAPIPath("/networking/security-groups/" + group)
	storePath := projectAPIPath("/storage/file-stores/" + prefix + "-fs")
	return []guardedWrite{{
		name: "security group", before: ruledGroupConfig(group, "22"), broken: ruledGroupConfig(group, "443"),
		path: groupPath, busy: updatingRow,
	}, {
		name:   "VPC binding",
		before: boundVPCConfig(prefix+"-vpc", false), broken: boundVPCConfig(prefix+"-vpc", true),
		busy: updatingRow,
	}, {
		name:   "file store",
		before: fileStoreConfig(prefix+"-fs", expansionFailsOnce, 512, oneConsumer),
		broken: fileStoreConfig(prefix+"-fs", expansionFailsOnce, 1024, oneConsumer),
		path:   storePath,
		busy: func(row map[string]any) {
			row["reconciling"] = true
			delete(row, "stateReason")
			delete(row, "stateMessage")
			delete(row, "statusReason")
			if op, ok := row["operation"].(map[string]any); ok {
				op["status"] = "running"
				delete(op, "completedAt")
			}
		},
	}}
}

// brokenRun prepares an object with a failed change, a saved repair plan, and a
// proxy that can alter subsequent read responses.
func (g guardedWrite) brokenRun(t *testing.T, b *busyObject, args ...string) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	c.write(formatHCL(g.before))
	c.must("apply", "-auto-approve")
	b.path, b.busy = g.path, g.busy
	if b.path == "" {
		b.path = projectAPIPath("/networking/vpcs/" + boundVPC(t, c))
	}
	c.write(formatHCL(g.broken))
	c.step("the change that fails", 1, "", "apply", "-auto-approve")
	c.must(append([]string{"plan", "-out=" + filepath.Join(c.dir, "repair")}, args...)...)
	b.proxy(t, c)
	b.armed.Store(true)
	return c
}

func boundVPC(t *testing.T, c *cliRun) string {
	t.Helper()
	var state struct {
		Values struct {
			RootModule struct {
				Resources []struct {
					Type   string
					Values struct{ VPC string }
				}
			} `json:"root_module"`
		}
	}
	if err := json.Unmarshal([]byte(c.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	for _, r := range state.Values.RootModule.Resources {
		if r.Type == vpcBindingType {
			return r.Values.VPC
		}
	}
	t.Fatal("state holds no VPC binding")
	return ""
}

func TestAccRepair_WaitsForAChangeStillRunning(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	for i, g := range guardedWrites(t, "rep-wait") {
		for _, args := range [][]string{nil, {"-destroy"}} {
			destroy := len(args) != 0
			if destroy && g.name == "security group" {
				continue // Its destroy sends no PATCH.
			}
			t.Run(fmt.Sprintf("%s destroy=%t", g.name, destroy), func(t *testing.T) {
				g := guardedWrites(t, fmt.Sprintf("rep-wait-%d-%t", i, destroy))[i]
				b := &busyObject{}
				b.left.Store(6)
				c := g.brokenRun(t, b, args...)
				c.step("apply over a running change", 0, "", "apply", filepath.Join(c.dir, "repair"))
				if b.early.Load() != 0 || b.wrote.Load() == 0 {
					t.Errorf("%d of %d writes went out while a change was running", b.early.Load(), b.wrote.Load())
				}
				c.must("destroy", "-auto-approve")
			})
		}
	}
}

func TestAccRepair_RefusesAnotherObjectUnderTheSameID(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "only the fake fails a change on request")
	for i, g := range guardedWrites(t, "rep-uid") {
		for _, args := range [][]string{nil, {"-destroy"}} {
			destroy := len(args) != 0
			t.Run(fmt.Sprintf("%s destroy=%t", g.name, destroy), func(t *testing.T) {
				g := guardedWrites(t, fmt.Sprintf("rep-uid-%d-%t", i, destroy))[i]
				b := &busyObject{uid: "00000000-0000-4000-8000-00000000dead"}
				c := g.brokenRun(t, b, args...)
				if out, code := c.runCode("apply", filepath.Join(c.dir, "repair")); code == 0 && !destroy {
					t.Errorf("the repair succeeded on another object:\n%s", out)
				}
				if n := b.wrote.Load(); n != 0 {
					t.Errorf("%d writes went to another object", n)
				}
				b.armed.Store(false)
				// The first destroy can find the groups still on the cluster's VPC.
				c.run("destroy", "-auto-approve")
				c.must("destroy", "-auto-approve")
				for range 20 {
					// State dropped it, so nothing else deletes it.
					if status, _, err := readFake(b.path); err != nil || status != http.StatusOK {
						break
					}
					sendFake(t, http.MethodDelete, b.path+"?force=true", "")
				}
			})
		}
	}
}
