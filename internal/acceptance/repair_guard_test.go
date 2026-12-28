package acceptance

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const markerOnly = "only the fake fails a change on request"

type fakeRow struct {
	State          string
	CapacityGiB    int64
	SecurityGroups []string
	Operation      struct{ ExecutionID, Status string }
	Rules          struct {
		Ingress []struct{ DestinationPortRange string }
	}
}

func rowOf(t *testing.T, path string) fakeRow {
	t.Helper()
	status, body, err := readFake(path)
	var row fakeRow
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &row) != nil {
		t.Fatalf("reading %s: %d %s %v", path, status, body, err)
	}
	return row
}

func setOperation(row map[string]any, field, value string) {
	if op, ok := row["operation"].(map[string]any); ok {
		op[field] = value
	}
}

func untilState(t *testing.T, path, state string) fakeRow {
	t.Helper()
	for range 60 {
		if row := rowOf(t, path); row.State == state {
			return row
		}
	}
	t.Fatalf("%s never read %s", path, state)
	return fakeRow{}
}

func mustSend(t *testing.T, method, path, body string) {
	t.Helper()
	if code, out := sendFake(t, method, path, body); code/100 != 2 {
		t.Fatalf("%s %s: %d %s", method, path, code, out)
	}
}

// markedCluster is a cluster and two groups, the second of which fails its
// first binding. extra goes into the cluster block.
func markedCluster(name, groups, extra string) string {
	config := strings.Replace(clusterGroupsConfig(name, clusterTypeRef, groups), name+"-sg-b", markedGroup(name), 1)
	return formatted(strings.Replace(config, "  cluster_type", extra+"  cluster_type", 1))
}

func formatted(config string) string { return string(hclwrite.Format([]byte(config))) }

func markedGroup(name string) string { return name + "-b-" + renderFailsOnce }

func onlyGroupA() string { return fmt.Sprintf("[%s.a.id]", securityGroupType) }

// brokenCluster has a failed change from no groups to both.
func brokenCluster(t *testing.T, name string) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	c.write(markedCluster(name, "[]", ""))
	c.must("apply", "-auto-approve")
	c.write(markedCluster(name, groupsBA, ""))
	c.step("the group change that fails", 1, "render did not land", "apply", "-auto-approve")
	return c
}

// destroyUnreferenced destroys a cluster whose configuration no longer names a
// group it holds. Terraform may delete that group first, which the platform
// refuses until the cluster is gone.
func destroyUnreferenced(c *cliRun) {
	c.t.Helper()
	c.run("destroy", "-auto-approve")
	c.must("destroy", "-auto-approve")
}

// TestAccRepairGuard_NewerSettingsAreKept checks that a repair doesn't
// overwrite settings changed between plan and apply.
func TestAccRepairGuard_NewerSettingsAreKept(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	saveRepair := func(c *cliRun) string {
		saved := filepath.Join(c.dir, "repair")
		c.must("plan", "-out="+saved)
		return saved
	}
	const stale = "changed after the plan"
	t.Run("cluster", func(t *testing.T) {
		const name = "rg-new-cl"
		c, path := brokenCluster(t, name), clusterAPIPath(name)
		saved := saveRepair(c)
		mustSend(t, http.MethodPatch, path, `{"securityGroups":["`+name+`-sg-a"]}`)
		untilState(t, path, "active")
		c.step("apply the stale repair", 1, stale, "apply", saved)
		if got := rowOf(t, path); !slices.Equal(got.SecurityGroups, []string{name + "-sg-a"}) {
			t.Errorf("the cluster holds %v", got.SecurityGroups)
		}
		c.step("plan again", 2, "", "plan", "-detailed-exitcode")
		c.must("apply", "-auto-approve")
		c.must("destroy", "-auto-approve")
	})
	t.Run("cluster still failed", func(t *testing.T) {
		const name = "rg-new-cl2"
		c, path := brokenCluster(t, name), clusterAPIPath(name)
		saved := saveRepair(c)
		row := rowOf(t, path)
		b := &busyObject{path: path, busy: func(row map[string]any) {
			setOperation(row, "executionId", "another-operation")
		}}
		b.left.Store(1000)
		b.proxy(t, c)
		b.armed.Store(true)
		c.step("apply over another failure", 1, "can't tell that a security group change is what failed", "apply", saved)
		if b.wrote.Load() != 0 || rowOf(t, path).Operation != row.Operation {
			t.Error("the cluster was written")
		}
		b.armed.Store(false)
		c.must("destroy", "-auto-approve")
	})
	t.Run("cluster repaired with the same list", func(t *testing.T) {
		const name = "rg-same-cl"
		c, path := brokenCluster(t, name), clusterAPIPath(name)
		saved := saveRepair(c)
		mustSend(t, http.MethodPatch, path, `{"securityGroups":["`+markedGroup(name)+`","`+name+`-sg-a"]}`)
		repaired := untilState(t, path, "active").Operation
		c.step("apply the repair", 0, "", "apply", saved)
		if rowOf(t, path).Operation != repaired {
			t.Error("the groups were sent again")
		}
		c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
	})
	t.Run("VPC binding", func(t *testing.T) {
		const name = "rg-new-vpc"
		c := newCLIRun(t)
		c.write(boundVPCConfig(name, false))
		c.must("apply", "-auto-approve")
		path := projectAPIPath("/networking/vpcs/" + boundVPC(t, c))
		c.write(boundVPCConfig(name, true))
		c.step("the binding that fails", 1, "", "apply", "-auto-approve")
		saved := saveRepair(c)
		mustSend(t, http.MethodPost, path, `{"securityGroups":["`+name+`-sg"]}`)
		untilState(t, path, "active")
		c.step("apply the stale repair", 1, stale, "apply", saved)
		if got := rowOf(t, path); !slices.Equal(got.SecurityGroups, []string{name + "-sg"}) {
			t.Errorf("the VPC holds %v", got.SecurityGroups)
		}
		c.must("apply", "-auto-approve")
		c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
	})
	t.Run("security group", func(t *testing.T) {
		const id = "rg-new-sg-" + renderFailsOnce
		path := projectAPIPath("/networking/security-groups/" + id)
		c := newCLIRun(t)
		c.write(ruledGroupConfig(id, "22"))
		c.must("apply", "-auto-approve")
		c.write(ruledGroupConfig(id, "443"))
		c.step("the rules that fail", 1, "", "apply", "-auto-approve")
		saved := saveRepair(c)
		mustSend(t, http.MethodPatch, path, `{"rules":{"egress":[],"ingress":[{"action":"permit","protocol":"tcp",`+
			`"sourcePrefix":"10.0.0.0/8","destinationPrefix":"10.0.0.0/8","destinationPortRange":"8443"}]}}`)
		untilState(t, path, "active")
		c.step("apply the stale repair", 1, stale, "apply", saved)
		if got := rowOf(t, path).Rules.Ingress; len(got) != 1 || got[0].DestinationPortRange != "8443" {
			t.Errorf("the group holds %v", got)
		}
		c.must("apply", "-auto-approve")
		c.step("plan", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
	})
	t.Run("file store", func(t *testing.T) {
		const name = "rg-new-fs"
		path := projectAPIPath("/storage/file-stores/" + name)
		c := newCLIRun(t)
		c.write(fileStoreConfig(name, expansionFailsOnce, 512, oneConsumer))
		c.must("apply", "-auto-approve")
		c.write(fileStoreConfig(name, expansionFailsOnce, 1024, oneConsumer))
		c.step("the expansion that fails", 1, "", "apply", "-auto-approve")
		saved := saveRepair(c)
		mustSend(t, http.MethodPatch, path, `{"capacityGiB":2048}`)
		c.step("apply the stale repair", 1, "has settled at 2048 GiB", "apply", saved)
		if got := rowOf(t, path).CapacityGiB; got != 2048 {
			t.Errorf("the store holds %d GiB", got)
		}
		c.write(fileStoreConfig(name, expansionFailsOnce, 2048, oneConsumer))
		c.must("destroy", "-auto-approve")
	})
}

// TestAccRepairGuard_GroupsDontHideAnotherFailure checks that a group edit
// can't mask a failed create or upgrade. The platform reports a failed cluster
// as active after any group change.
func TestAccRepairGuard_GroupsDontHideAnotherFailure(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	refused := func(t *testing.T, c *cliRun, name string) {
		t.Helper()
		c.step("edit the groups", 1, "can't tell that a security group change is what failed", "apply", "-auto-approve")
		if got := rowOf(t, clusterAPIPath(name)).State; got != "failed" {
			t.Errorf("the cluster reads %s", got)
		}
		destroyUnreferenced(c)
	}
	t.Run("kept create", func(t *testing.T) {
		const name = "rg-create"
		extra := "  display_name = \"" + createFails + "\"\n  on_failed = \"keep\"\n" + keepCreate
		c := newCLIRun(t)
		c.write(markedCluster(name, onlyGroupA(), extra))
		c.runCode("apply", "-auto-approve")
		c.write(markedCluster(name, "[]", extra))
		refused(t, c, name)
	})
	group := func(name string) string {
		return fmt.Sprintf("\nresource %q \"x\" {\n  id = %q\n}\n", securityGroupType, name+"-sg")
	}
	line := "  security_groups = [" + securityGroupType + ".x.id]\n"
	t.Run("imported create", func(t *testing.T) {
		const name = "rg-import"
		c := newCLIRun(t)
		failedWithoutProof(t, c, name, createFails)
		base := importedFailed(name, createFails, "")
		c.write(base)
		c.must("import", clusterType+".test", name)
		c.write(formatted(strings.Replace(base, "  node_pool", line+"  node_pool", 1) + group(name)))
		refused(t, c, name)
	})
	t.Run("upgrade", func(t *testing.T) {
		const name = "rg-upgrade"
		config := func(version int, groups string) string {
			return strings.Replace(inferenceConfig(name, version, 2), "  }\n}\n", "  }\n"+groups+"}\n", 1) + group(name)
		}
		c := newCLIRun(t)
		c.write(config(2, ""))
		c.must("apply", "-auto-approve")
		c.write(config(5, ""))
		c.step("the upgrade that fails", 1, "", "apply", "-auto-approve")
		c.write(config(4, line))
		refused(t, c, name)
	})
}

// The apply that sent the groups stopped waiting before they failed.
func TestAccRepairGuard_FailsAfterTheApplyStopped(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	repaired := func(t *testing.T, c *cliRun) {
		t.Helper()
		out, code := c.runCode("plan", "-detailed-exitcode")
		if code != 2 || !strings.Contains(out, repairPlanned) || strings.Contains(out, "-replace") {
			t.Errorf("plan exited %d:\n%s", code, out)
		}
		c.step("repair", 0, "", "apply", "-auto-approve")
		c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
	}
	for _, refreshed := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout refreshed=%t", refreshed), func(t *testing.T) {
			name := fmt.Sprintf("rg-late-%t", refreshed)
			path := clusterAPIPath(name)
			var sent, released atomic.Bool
			c := newCLIRun(t)
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, path, func(row map[string]any) int {
					if sent.Load() && !released.Load() {
						updatingRow(row)
						setOperation(row, "status", "running")
					}
					return http.StatusOK
				})
			}, func(_ http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodPatch && req.URL.Path == path {
					sent.Store(true)
				}
				return false
			})
			limit := "  timeouts {\n    update = \"5s\"\n  }\n"
			c.write(markedCluster(name, "[]", limit))
			c.must("apply", "-auto-approve")
			c.write(markedCluster(name, groupsBA, limit))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || strings.Contains(out, "-replace") {
				t.Errorf("the apply that stops waiting exited %d:\n%s", code, out)
			}
			if refreshed {
				c.must("apply", "-refresh-only", "-auto-approve")
			}
			untilState(t, path, "failed")
			released.Store(true)
			repaired(t, c)
		})
	}
}

// A failed change made outside Terraform looks like any other failure, so the
// provider sends nothing until the change is finished where it was made.
func TestAccRepairGuard_FailedOutsideIsRefused(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-outside"
	path := clusterAPIPath(name)
	groups := `{"securityGroups":["` + markedGroup(name) + `","` + name + `-sg-a"]}`
	c := newCLIRun(t)
	c.write(markedCluster(name, "[]", ""))
	c.must("apply", "-auto-approve")
	mustSend(t, http.MethodPatch, path, groups)
	failed := untilState(t, path, "failed").Operation
	c.write(markedCluster(name, onlyGroupA(), ""))
	c.step("change the groups", 1, "Send the list again through the API", "apply", "-auto-approve")
	if rowOf(t, path).Operation != failed {
		t.Error("the cluster was written")
	}
	mustSend(t, http.MethodPatch, path, groups)
	untilState(t, path, "active")
	c.step("change them once it's active", 0, "", "apply", "-auto-approve")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}

// TestAccRepairGuard_RemovedAttribute omits `security_groups`. The plan must
// show the platform's current list and the repair must resend it.
func TestAccRepairGuard_RemovedAttribute(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-removed"
	c := brokenCluster(t, name)
	c.write(markedCluster(name, "", ""))
	c.step("plan", 2, "sends the list the platform holds again", "plan", "-detailed-exitcode")
	c.step("apply", 0, "", "apply", "-auto-approve")
	if got := rowOf(t, clusterAPIPath(name)); got.State != "active" || len(got.SecurityGroups) != 2 {
		t.Errorf("the cluster reads %s with %v", got.State, got.SecurityGroups)
	}
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	destroyUnreferenced(c)
}

func TestAccRepairGuard_CancelledGroupChange(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-cancel"
	path := clusterAPIPath(name)
	var cancelled atomic.Bool
	c := newCLIRun(t)
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method != http.MethodPatch || resp.Request.URL.Path != path || cancelled.Swap(true) {
			return nil
		}
		_, body, err := readFake(path)
		var row fakeRow
		if err = errors.Join(err, json.Unmarshal(body, &row)); err != nil {
			return err
		}
		if code, out := sendFake(t, http.MethodPost, path+"/cancel", fmt.Sprintf(`{"executionId":%q}`, row.Operation.ExecutionID)); code/100 != 2 {
			return fmt.Errorf("cancel: %d %s", code, out)
		}
		return nil
	}, nil)
	c.write(markedCluster(name, "[]", ""))
	c.must("apply", "-auto-approve")
	c.write(markedCluster(name, groupsBA, ""))
	c.step("the change that's cancelled", 1, "", "apply", "-auto-approve")
	untilState(t, path, "failed")
	c.step("the cancelled list isn't planned", 0, "security group change was cancelled", "plan", "-detailed-exitcode")
	c.write(markedCluster(name, onlyGroupA(), ""))
	c.step("another list", 0, "", "apply", "-auto-approve")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}

func TestAccRepairGuard_ExpansionThatNeverLands(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const never = "fake-expansion-fails"
	broken := func(t *testing.T, name string) *cliRun {
		t.Helper()
		c := newCLIRun(t)
		c.addEnv(provider.EnvVar("POLL_INTERVAL"), "100ms")
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.must("apply", "-auto-approve")
		c.write(fileStoreConfig(name, never, 1024, oneConsumer))
		c.step("the expansion", 1, "STORAGE_ERROR", "apply", "-auto-approve")
		c.step("the expansion again", 1, "STORAGE_ERROR", "apply", "-auto-approve")
		return c
	}
	t.Run("go back", func(t *testing.T) {
		const name = "rg-back"
		c := broken(t, name)
		c.step("the way back", 2, "set `capacity_gib` back to 512", "plan", "-detailed-exitcode")
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.step("apply the old size", 0, "", "apply", "-auto-approve")
		c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
		c.write(fileStoreConfig(name, never, 256, oneConsumer))
		c.step("a real shrink", 1, "cannot be shrunk", "plan")
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.must("destroy", "-auto-approve")
	})
	t.Run("go back from a larger one", func(t *testing.T) {
		const name = "rg-back-larger"
		c := broken(t, name)
		c.write(fileStoreConfig(name, never, 2048, oneConsumer))
		c.step("the larger expansion", 1, "STORAGE_ERROR", "apply", "-auto-approve")
		c.step("the way back", 2, "set `capacity_gib` back to 512", "plan", "-detailed-exitcode")
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.step("apply the old size", 0, "", "apply", "-auto-approve")
		c.must("destroy", "-auto-approve")
	})
	t.Run("destroy with the old size", func(t *testing.T) {
		const name = "rg-back-destroy"
		c := broken(t, name)
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.step("destroy", 0, "", "destroy", "-auto-approve")
	})
	t.Run("unknown old size", func(t *testing.T) {
		const name = "rg-back-import"
		c := broken(t, name)
		c.must("state", "rm", fileStoreType+".test")
		c.must("import", fileStoreType+".test", name)
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.step("apply", 1, "earlier size isn't known", "apply", "-auto-approve")
		c.step("destroy", 0, "", "destroy", "-auto-approve")
	})
}

// loseAnswers replaces the answer to the next PATCH of path with a 502 while
// the returned switch is on.
func loseAnswers(t *testing.T, c *cliRun, path string) *atomic.Bool {
	t.Helper()
	var lose atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == path && lose.Swap(false) {
			return rewriteResponse(resp, http.StatusBadGateway, map[string]any{})
		}
		return nil
	}, nil)
	return &lose
}

func TestAccRepairGuard_LostAnswer(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("cluster first=%t", first), func(t *testing.T) {
			name := fmt.Sprintf("rg-lost-%t", first)
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			lose := loseAnswers(t, c, path)
			c.write(markedCluster(name, "[]", ""))
			c.must("apply", "-auto-approve")
			c.write(markedCluster(name, groupsBA, ""))
			lose.Store(first)
			c.step("the change that fails", 1, "", "apply", "-auto-approve")
			untilState(t, path, "failed")
			if !first {
				lose.Store(true)
				c.step("the repair whose answer is lost", 1, "", "apply", "-auto-approve")
				untilState(t, path, "active")
			}
			c.step("apply again", 0, "", "apply", "-auto-approve")
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
	t.Run("file store", func(t *testing.T) {
		const name, never = "rg-lost-fs", "fake-expansion-fails"
		c := newCLIRun(t)
		path := projectAPIPath("/storage/file-stores/" + name)
		lose := loseAnswers(t, c, path)
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.must("apply", "-auto-approve")
		c.write(fileStoreConfig(name, never, 1024, oneConsumer))
		lose.Store(true)
		c.step("the expansion whose answer is lost", 1, "", "apply", "-auto-approve")
		for range 60 {
			if rowOf(t, path).Operation.Status == "failed" {
				break
			}
		}
		c.step("the expansion again", 1, "", "apply", "-auto-approve")
		c.write(fileStoreConfig(name, never, 512, oneConsumer))
		c.step("go back", 0, "", "apply", "-auto-approve")
		c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
		c.must("destroy", "-auto-approve")
	})
}

// TestAccRepairGuard_FailedChangeWithoutARecord imports a cluster without a
// record of its failed group change. It sends the API request from the error
// and checks that the change completes.
func TestAccRepairGuard_FailedChangeWithoutARecord(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-reimport"
	path := clusterAPIPath(name)
	c := brokenCluster(t, name)
	c.must("state", "rm", clusterType+".test")
	c.must("import", clusterType+".test", name)
	c.write(markedCluster(name, onlyGroupA(), ""))
	body := `{"securityGroups": ["` + name + `-sg-a"]}`
	c.step("change the groups", 1, "PATCH "+path+" with the body "+body, "apply", "-auto-approve")
	mustSend(t, http.MethodPatch, path, body)
	untilState(t, path, "active")
	c.step("apply", 0, "", "apply", "-auto-approve")
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
}

// Only the consumer's removal failed, so the store may have grown.
func TestAccRepairGuard_GrownStoreIsNotShrunk(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-grown"
	c := newCLIRun(t)
	c.write(fileStoreConfig(name, revokeFailsOnce, 512, twoConsumers))
	c.must("apply", "-auto-approve")
	c.write(fileStoreConfig(name, revokeFailsOnce, 1024, oneConsumer))
	c.step("grow and remove a consumer", 1, "", "apply", "-auto-approve")
	if out, _ := c.runCode("plan"); strings.Contains(out, "back to 512") {
		t.Errorf("the plan advises a shrink:\n%s", out)
	}
	c.write(fileStoreConfig(name, revokeFailsOnce, 512, oneConsumer))
	c.step("the old size", 1, "earlier size isn't known", "apply", "-auto-approve")
	c.write(fileStoreConfig(name, revokeFailsOnce, 1024, oneConsumer))
	c.must("apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
}

// An earlier growth landed, or may have, before a larger one fails. Going back
// may only name a size that can't be below what the store has.
func TestAccRepairGuard_LandedExpansionIsNotTakenBack(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const never = "fake-expansion-fails"
	for mode, first := range map[string]func(c *cliRun, name string, lose *atomic.Bool){
		"lost answer": func(c *cliRun, name string, lose *atomic.Bool) {
			c.write(fileStoreConfig(name, "plain", 512, oneConsumer))
			c.must("apply", "-auto-approve")
			lose.Store(true)
			c.write(fileStoreConfig(name, "plain", 1024, oneConsumer))
			c.step("the growth whose answer is lost", 1, "", "apply", "-auto-approve")
		},
		"timeout": func(c *cliRun, name string, _ *atomic.Bool) {
			c.write(fileStoreConfig(name, "plain", 512, oneConsumer))
			c.must("apply", "-auto-approve")
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "5s")
			c.write(formatted(strings.Replace(fileStoreConfig(name, "plain", 1024, oneConsumer),
				"  capacity_gib", "  timeouts {\n    update = \"300ms\"\n  }\n  capacity_gib", 1)))
			c.step("the growth that times out", 1, "", "apply", "-auto-approve")
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "50ms")
		},
		"failed removal": func(c *cliRun, name string, _ *atomic.Bool) {
			c.write(fileStoreConfig(name, revokeFailsOnce, 512, twoConsumers))
			c.must("apply", "-auto-approve")
			c.write(fileStoreConfig(name, revokeFailsOnce, 1024, oneConsumer))
			c.step("the growth beside a removal that fails", 1, "", "apply", "-auto-approve")
		},
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			name := "rg-landed-" + strings.ReplaceAll(mode, " ", "-")
			path := projectAPIPath("/storage/file-stores/" + name)
			c := newCLIRun(t)
			first(c, name, loseAnswers(t, c, path))
			c.write(fileStoreConfig(name, never, 2048, oneConsumer))
			c.step("a larger growth that fails", 1, "STORAGE_ERROR", "apply", "-auto-approve")
			c.step("the way back", 2, "set `capacity_gib` back to 1024", "plan", "-detailed-exitcode")
			c.write(fileStoreConfig(name, never, 512, oneConsumer))
			c.step("the size before both", 1, "Nothing was sent", "apply", "-auto-approve")
			if got := rowOf(t, path).CapacityGiB; got != 2048 {
				t.Errorf("the store asks for %d GiB, want 2048", got)
			}
			c.write(fileStoreConfig(name, never, 1024, oneConsumer))
			c.step("go back", 0, "", "apply", "-auto-approve")
			c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			c.must("destroy", "-auto-approve")
		})
	}
}

// TestAccRepairGuard_VersionRefusalKeepsTheRepair checks that the error doesn't
// recommend `on_failed = "keep"` because that setting disables the repair.
func TestAccRepairGuard_VersionRefusalKeepsTheRepair(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const name = "rg-version"
	config := func(version int, groups string) string {
		return formatted(strings.Replace(inferenceConfig(name, version, 2), "  }\n}\n", "  }\n  security_groups = "+groups+"\n}\n", 1) +
			fmt.Sprintf("\nresource %q \"x\" {\n  id = %q\n}\n", securityGroupType, markedGroup(name)))
	}
	group := "[" + securityGroupType + ".x.id]"
	c := newCLIRun(t)
	c.write(config(2, "[]"))
	c.must("apply", "-auto-approve")
	c.write(config(2, group))
	c.step("the group change that fails", 1, "", "apply", "-auto-approve")
	c.write(config(3, group))
	for _, command := range [][]string{{"plan"}, {"apply", "-auto-approve"}} {
		if out, _ := c.runCode(command...); !strings.Contains(out, "the version in state") || strings.Contains(out, "Set `on_failed") {
			t.Errorf("%v:\n%s", command, out)
		}
	}
	c.write(config(2, group))
	c.step("repair", 0, "", "apply", "-auto-approve")
	c.must("destroy", "-auto-approve")
}
