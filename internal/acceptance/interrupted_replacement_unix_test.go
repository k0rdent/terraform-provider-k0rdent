//go:build unix

package acceptance

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestAccInterruptedReplacement_FileStoreWarnsBeforeApply(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-store-replacement"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: fileStoreAddr,
		path: fileStorePath(map[string]string{
			"region": accRegion, "project": accProject, "id": id,
		}),
		importID:   scopedImport(id),
		guarded:    true,
		planAdopts: true,
		config: func(replacement, allow bool) string {
			shareType := "general"
			if replacement {
				shareType = "high-speed"
			}
			return fmt.Sprintf(`
resource %q "test" {
  id            = %q
  share_type    = %q
  capacity_gib  = 512
  allow_replace = %t
}
`, fileStoreType, id, shareType, allow)
		},
	})
}

func TestAccInterruptedReplacement_ProjectWarnsBeforeApply(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-project-replacement"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: projectType + ".test",
		path: projectPath(map[string]string{
			"organization_id": accOrg, "id": id,
		}),
		importID:        accOrg + "/" + id,
		guarded:         true,
		explicitReplace: true,
		planAdopts:      true,
		config: func(_, allow bool) string {
			return fmt.Sprintf(`
resource %q "test" {
  id              = %q
  organization_id = %q
  region          = %q
  allow_replace   = %t
}
`, projectType, id, accOrg, accRegion, allow)
		},
	})
}

func TestAccInterruptedReplacement_NetworkRecovers(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-network-replacement"
	const token = "acc-interrupted-network-token"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: networkType + ".test",
		path: networkPath(map[string]string{
			"region": accRegion, "project": accProject, "id": id,
		}),
		importID:        scopedImport(id),
		guarded:         true,
		explicitReplace: true,
		recovers:        true,
		mismatchedConfig: func(config string) string {
			mismatched := strings.Replace(config, fmt.Sprintf("create_token  = %q", token),
				fmt.Sprintf("create_token  = %q", token+"-different"), 1)
			if mismatched == config {
				t.Fatalf("different-token configuration didn't replace create_token %q", token)
			}
			return mismatched
		},
		config: func(_, allow bool) string {
			return fmt.Sprintf(`
resource %q "test" {
  id            = %q
  create_token  = %q
  allow_replace = %t
  evpn          = { service_type = "l3vpn", vlan_id = "auto" }
}
`, networkType, id, token, allow)
		},
	})
}

func TestAccInterruptedReplacement_NetworkRefusesWithoutToken(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-network-no-token"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: networkType + ".test",
		path: networkPath(map[string]string{
			"region": accRegion, "project": accProject, "id": id,
		}),
		importID:        scopedImport(id),
		guarded:         true,
		explicitReplace: true,
		planAdopts:      true,
		config: func(_, allow bool) string {
			return fmt.Sprintf(`
resource %q "test" {
  id            = %q
  allow_replace = %t
  evpn          = { service_type = "l3vpn", vlan_id = "auto" }
}
`, networkType, id, allow)
		},
	})
}

func TestAccInterruptedReplacement_SubnetRefusesWithoutToken(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-subnet-replacement"
	const network = id + "-net"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: subnetType + ".test",
		path: subnetPath(map[string]string{
			"region": accRegion, "project": accProject, "network": network, "id": id,
		}),
		parentAddress:   networkType + ".parent",
		importID:        scopedImport(network) + "/" + id,
		guarded:         true,
		explicitReplace: true,
		planAdopts:      true,
		config: func(_, allow bool) string {
			return fmt.Sprintf(`
resource %q "parent" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
resource %q "test" {
  id            = %q
  network       = %s.parent.id
  address_pool  = %q
  prefix_length = 24
  allow_replace = %t
}
`, networkType, network, subnetType, id, networkType,
				"/v1/regions/"+accRegion+"/networking/address-pools/"+accAddressPool, allow)
		},
	})
}

func TestAccInterruptedReplacement_SecurityGroupRefusesWithoutToken(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-group-replacement"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: securityGroupAddr,
		path: securityGroupPath(map[string]string{
			"region": accRegion, "project": accProject, "id": id,
		}),
		importID:        scopedImport(id),
		explicitReplace: true,
		planAdopts:      true,
		config: func(_, _ bool) string {
			return securityGroupConfig(id, false)
		},
	})
}

func TestAccInterruptedReplacement_TaintedHeldObjectPlansReplace(t *testing.T) {
	t.Parallel()
	const subnetID = "acc-tainted-held-subnet"
	const subnetNetwork = subnetID + "-net"
	const peeringID = "acc-tainted-held-peering"
	const peeringOwner = peeringID + "-owner"
	const derivedPeeringOwner = "acc-tainted-held-derived-peering-owner"
	for _, tc := range []struct {
		name, address, config string
		derived               bool
	}{
		{
			name: "file_store", address: fileStoreAddr,
			config: fmt.Sprintf(`
resource %q "test" {
  id            = %q
  share_type    = "general"
  capacity_gib  = 10
  allow_replace = true
}
`, fileStoreType, "acc-tainted-held-store"),
		},
		{
			name: "network", address: networkAddr,
			config: fmt.Sprintf(`
resource %q "test" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
`, networkType, "acc-tainted-held-network"),
		},
		{
			name: "subnet", address: subnetAddr,
			config: fmt.Sprintf(`
resource %q "parent" {
  id   = %q
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
resource %q "test" {
  id            = %q
  network       = %s.parent.id
  address_pool  = %q
  prefix_length = 24
}
`, networkType, subnetNetwork, subnetType, subnetID, networkType,
				"/v1/regions/"+accRegion+"/networking/address-pools/"+accAddressPool),
		},
		{
			name: "vpc_peering", address: peeringAddr,
			config: peeringConfig(peeringOwner, peeringID,
				"/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference"),
		},
		{
			name: "vpc_peering_derived_id", address: peeringAddr, derived: true,
			config: strings.Replace(peeringConfig(derivedPeeringOwner, peeringID,
				"/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference"),
				fmt.Sprintf("  id         = %q\n", peeringID), "  create_token = \"acc-tainted-held-token\"\n", 1),
		},
		{
			name: "security_group", address: securityGroupAddr,
			config: securityGroupConfig("acc-tainted-held-group", false),
		},
		{
			name: "project", address: projectType + ".test",
			config: fmt.Sprintf(`
resource %q "test" {
  id              = %q
  organization_id = %q
  region          = %q
  allow_replace   = true
}
`, projectType, "acc-tainted-held-project", accOrg, accRegion),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeOnly(t, "the tainted replacement plan needs the local fake")
			c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
			c.write(formatHCL(tc.config))
			c.must("init", "-input=false")
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			uid := c.cliInstance(tc.address).Attributes.UID
			c.must("taint", tc.address)
			plan := c.must("plan")
			taintLine := "# " + tc.address + " " + taintedReplaced(t)
			if !slices.ContainsFunc(strings.Split(plan, "\n"), func(line string) bool {
				return strings.TrimSpace(line) == taintLine
			}) {
				t.Errorf("tainted held object plan is missing the line %q:\n%s", taintLine, plan)
			}
			advice := []string{"tainted, the apply can delete it. To keep it, run `terraform untaint '<address>'` and plan again.", adoptLine(uid)}
			if tc.derived {
				advice = []string{"An object already exists at the derived ID", "To replace the object with refresh skipped, change `create_token` instead"}
			}
			mustSay(t, "tainted held object plan", plan, advice...)
			mustNotSay(t, "tainted held object plan", plan, "A create from empty state fails when this id is in use.")
		})
	}
}

func TestAccInterruptedReplacement_VPCPeeringRefusesWithoutToken(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-peering-replacement"
	const owner = id + "-owner"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address: peeringAddr,
		path: peeringPath(map[string]string{
			"region": accRegion, "project": accProject, "vpc": "vpc-" + owner, "id": id,
		}),
		parentAddress:   clusterAddr,
		importID:        scopedImport("vpc-"+owner) + "/" + id,
		explicitReplace: true,
		planAdopts:      true,
		planAdvice:      "take it over with this line",
		config: func(_, _ bool) string {
			return peeringConfig(owner, id, "/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference")
		},
	})
}

func TestAccInterruptedReplacement_ClusterRecovers(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-cluster-replacement"
	const token = "acc-interrupted-cluster-token"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address:         clusterAddr,
		path:            clusterAPIPath(id),
		importID:        scopedImport(id),
		guarded:         true,
		explicitReplace: true,
		recovers:        true,
		config: func(_, allow bool) string {
			config := strings.Replace(clusterConfig(id, 1), "  node_pool = {\n",
				fmt.Sprintf("\n  allow_replace = %t\n  create_token  = %q\n\n  node_pool = {\n    %q = { node_count = 1 }\n", allow, token, accControlPlanePool), 1)
			return string(hclwrite.Format([]byte(config)))
		},
	})
}

func TestAccInterruptedReplacement_ClusterRefusesWithoutToken(t *testing.T) {
	t.Parallel()
	const id = "acc-interrupted-cluster-no-token"
	verifyInterruptedReplacement(t, interruptedReplacement{
		address:         clusterAddr,
		path:            clusterAPIPath(id),
		importID:        scopedImport(id),
		guarded:         true,
		explicitReplace: true,
		planAdopts:      true,
		config: func(_, allow bool) string {
			return strings.Replace(clusterConfig(id, 1), "  node_pool",
				fmt.Sprintf("\n  allow_replace = %t\n\n  node_pool", allow), 1)
		},
	})
}

type interruptedReplacement struct {
	address, path, importID string
	parentAddress           string
	guarded                 bool
	explicitReplace         bool
	planAdopts              bool
	// planAdvice is what the plan says before the takeover line, if it differs from the other kinds.
	planAdvice       string
	recovers         bool
	mismatchedConfig func(string) string
	config           func(replacement, allow bool) string
}

func verifyInterruptedReplacement(t *testing.T, test interruptedReplacement) {
	t.Helper()
	fakeOnly(t, "the replacement POST must be held against the local fake")
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	t.Cleanup(func() { removeInterruptedReplacementFromFake(t, test.path) })
	collection := test.path[:strings.LastIndex(test.path, "/")]
	gate := newReplacementAdmissionGate(t, collection)
	c.addEnv("K0RDENT_ENDPOINT", gate.URL)
	c.write(test.config(false, true))
	c.must("init", "-input=false")
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	replacementStoredUID(t, test.path, http.StatusOK)
	c.write(test.config(true, true))
	args := []string{"plan", "-out=replacement.tfplan"}
	if test.explicitReplace {
		args = append(args, "-replace="+test.address)
	}
	lists := gate.lists.Load()
	plan := c.must(args...)
	mustSay(t, "replacement plan", plan, "1 to add, 0 to change, 1 to destroy")
	if test.address == peeringAddr {
		mustNotSay(t, "peering replacement plan", plan, "terraform import '<address>'")
		if got := gate.lists.Load() - lists; got != 1 {
			t.Fatalf("peering replacement plan sent %d peering list requests, want one", got)
		}
	}
	statePath := filepath.Join(c.dir, "terraform.tfstate")
	tofu := underOpenTofu(t)
	serialAbove := int64(-1)
	if !tofu {
		beforeApply, err := readInterruptedReplacementState(statePath, test.parentAddress)
		if err != nil {
			t.Fatalf("read pre-apply state: %v", err)
		}
		serialAbove = beforeApply.serial
	}
	gate.armed.Store(true)
	out, applyErr := c.runWithCoreFirstInterruption(c.signalAfterCoreFirst(gate.held, func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		killInterruptedReplacementCoreFirst(t, cmd, coreExited, nil)
	}), "apply", "-input=false", "-no-color", "replacement.tfplan")
	var exited *exec.ExitError
	if !errors.As(applyErr, &exited) {
		t.Fatalf("expected the killed apply to exit with an error, got %v:\n%s", applyErr, out)
	}
	status, ok := exited.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("apply exit status = %v, want SIGKILL", status)
	}
	if !tofu {
		state, err := readInterruptedReplacementStateWithIO(statePath, test.parentAddress, test.address, serialAbove, os.ReadFile)
		if err != nil {
			t.Fatalf("post-kill Terraform state for %s: %v (%s)", test.address, err, state.summary)
		}
		t.Logf("post-kill assertion serial=%d state=%s", state.serial, state.summary)
	}
	logInterruptedReplacementStates(t, c.dir)
	replacementStoredUID(t, test.path, http.StatusNotFound)
	gate.release()
	select {
	case code := <-gate.result:
		if code != http.StatusCreated {
			t.Fatalf("late create answered HTTP %d, want 201", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the fake didn't answer the released create")
	}
	uid := replacementStoredUID(t, test.path, http.StatusOK)
	if tofu {
		retained, summary, err := readOpenTofuReplacementBinding(statePath, test.address)
		if err != nil {
			t.Fatalf("post-kill OpenTofu state for %s: %v (%s)", test.address, err, summary)
		}
		if retained {
			t.Logf("OpenTofu post-kill binding path=retained address=%q state=%s", test.address, summary)
			c.must("state", "rm", test.address)
		} else {
			t.Logf("OpenTofu post-kill binding path=already-absent address=%q state=%s", test.address, summary)
		}
	}
	requireUnboundReplacement(t, c, test.address)

	c.must("init", "-input=false")
	allowances := []bool{true}
	if test.guarded {
		allowances = append(allowances, false)
	}
	for _, allow := range allowances {
		c.write(test.config(true, allow))
		plan := c.must("plan")
		t.Logf("retry plan with allow_replace=%t create addresses=%v", allow, plannedCreateAddresses(plan))
		mustSay(t, fmt.Sprintf("retry plan with allow_replace=%t", allow), plan, "1 to add, 0 to change, 0 to destroy")
		if !test.recovers && test.planAdopts {
			mustSay(t, "retry plan advice", plan, cmp.Or(test.planAdvice, "put this line in the resource, and apply again."), adoptLine(uid))
		}
	}
	if test.recovers {
		if test.mismatchedConfig != nil {
			c.write(test.mismatchedConfig(test.config(true, false)))
			mismatchOut, code := c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Fatalf("apply with a different configuration exited %d, want 1:\n%s", code, mismatchOut)
			}
			mustSay(t, "different configuration", mismatchOut, "already exists", "does not exactly match")
			requireUnboundReplacement(t, c, test.address)
			c.write(test.config(true, false))
		}
		posts := gate.posts.Load()
		retryOut := c.must("apply", "-auto-approve")
		mustSay(t, "retry apply", retryOut, "1 added, 0 changed, 0 destroyed")
		if got := gate.posts.Load(); got != posts {
			t.Fatalf("retry sent %d create requests, want none", got-posts)
		}
		if got := replacementStoredUID(t, test.path, http.StatusOK); got != uid {
			t.Fatalf("recovery changed the replacement UID from %q to %q", uid, got)
		}
		mustSay(t, "settled plan", c.must("plan", "-detailed-exitcode"), "No changes.")
		return
	}
	c.write(test.config(true, true))
	posts := gate.posts.Load()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("retry apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "retry apply", out, "already exists", "put this line in the resource, and apply again.", adoptLine(uid))
	requireUnboundReplacement(t, c, test.address)

	// Following the advice recovers the object. An import still does too.
	c.write(inLast(test.config(true, true), "  "+adoptLine(uid)+"\n"))
	mustSay(t, "apply with the UID", c.must("apply", "-auto-approve"), "1 added, 0 changed, 0 destroyed")
	c.step("plan after the takeover", 0, "No changes", "plan", "-detailed-exitcode")
	if got := c.heldUID(test.address); got != uid {
		t.Errorf("state holds UID %q after the takeover, want %q", got, uid)
	}
	c.write(test.config(true, true))
	c.must("state", "rm", test.address)
	c.must("import", test.address, test.importID)
	if got := gate.posts.Load(); got != posts {
		t.Errorf("the refused retry and the recoveries sent %d create requests, want none", got-posts)
	}
	if got := replacementStoredUID(t, test.path, http.StatusOK); got != uid {
		t.Errorf("the replacement's UID changed from %q to %q", uid, got)
	}
}

func (c *cliRun) runWithCoreFirstInterruption(started func(*exec.Cmd, <-chan struct{}), args ...string) (string, error) {
	c.t.Helper()
	cmd := c.command(args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stdout
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Logf("apply event=apply.start time=%s pid=%d process_group=%d cwd=%q", interruptedReplacementLogTime(), cmd.Process.Pid, cmd.Process.Pid, c.dir)
	var waitErr error
	coreExited := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(coreExited)
	}()
	started(cmd, coreExited)
	<-coreExited
	return stdout.String(), waitErr
}

func killInterruptedReplacementCoreFirst(t *testing.T, cmd *exec.Cmd, coreExited <-chan struct{}, beforeGroupKill func()) {
	t.Helper()
	killInterruptedReplacementCoreFirstWithProcessGroupLister(t, cmd, coreExited, beforeGroupKill, interruptedReplacementProcessGroupPIDs)
}

func killInterruptedReplacementProcessGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	// macOS reports EPERM for a process group with no live members.
	if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
		return nil
	}
	return err
}

func killInterruptedReplacementCoreFirstWithProcessGroupLister(
	t *testing.T,
	cmd *exec.Cmd,
	coreExited <-chan struct{},
	beforeGroupKill func(),
	listProcessGroup func(int) ([]int, error),
) {
	t.Helper()
	pid := cmd.Process.Pid
	t.Logf("apply event=sigkill.core time=%s pid=%d process_group=%d", interruptedReplacementLogTime(), pid, pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Errorf("kill Terraform core: %v", err)
		gateErr := killInterruptedReplacementProcessGroup(pid)
		<-coreExited
		if gateErr != nil {
			t.Errorf("kill the apply process group after the core kill failed: %v", gateErr)
		}
		return
	}
	<-coreExited
	t.Logf("apply event=core.exited time=%s pid=%d process_group=%d status=%q", interruptedReplacementLogTime(), pid, pid, cmd.ProcessState.String())
	if beforeGroupKill != nil {
		beforeGroupKill()
	}
	remaining, err := listProcessGroup(pid)
	if err != nil {
		t.Errorf("find the remaining apply processes: %v", err)
		return
	}
	t.Logf("apply event=group.members time=%s process_group=%d pids=%v", interruptedReplacementLogTime(), pid, remaining)
	for _, member := range remaining {
		t.Logf("apply event=sigkill.group.member time=%s process_group=%d pid=%d", interruptedReplacementLogTime(), pid, member)
		if err := syscall.Kill(member, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill remaining apply process %d: %v", member, err)
		}
	}
	requireInterruptedReplacementProcessGroupGone(t, pid, listProcessGroup)
}

func requireInterruptedReplacementProcessGroupGone(t *testing.T, pgid int, listProcessGroup func(int) ([]int, error)) {
	t.Helper()
	var remaining []int
	var listErr error
	if !testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, func(context.Context) bool {
		remaining, listErr = listProcessGroup(pgid)
		return listErr == nil && len(remaining) == 0
	}) {
		t.Errorf("process group %d still has members %v after the group kill (last list error: %v)", pgid, remaining, listErr)
		return
	}
	t.Logf("apply event=group.empty time=%s process_group=%d", interruptedReplacementLogTime(), pgid)
}

func removeInterruptedReplacementFromFake(t *testing.T, path string) {
	t.Helper()
	status, body, err := callFake(http.MethodDelete, path)
	if err != nil {
		t.Errorf("cleanup delete of %s: %v", path, err)
		return
	}
	if status == http.StatusNotFound {
		return
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusNoContent && status != http.StatusConflict {
		t.Errorf("cleanup delete of %s answered %d: %s", path, status, body)
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for range 200 {
		status, _, err = readFakeStore(path)
		if err != nil {
			t.Errorf("cleanup read of %s: %v", path, err)
			return
		}
		if status == http.StatusNotFound {
			return
		}
		<-ticker.C
	}
	t.Errorf("cleanup left %s in the fake with status %d", path, status)
}

type interruptedReplacementStateSnapshot struct {
	serial  int64
	summary string
}

func readInterruptedReplacementState(path, parentAddress string) (interruptedReplacementStateSnapshot, error) {
	return readInterruptedReplacementStateWithIO(path, parentAddress, "", -1, os.ReadFile)
}

func readInterruptedReplacementStateWithIO(
	path, parentAddress, absentAddress string,
	serialAbove int64,
	readFile func(string) ([]byte, error),
) (interruptedReplacementStateSnapshot, error) {
	raw, err := readFile(path)
	if err != nil {
		return interruptedReplacementStateSnapshot{}, err
	}
	return parseInterruptedReplacementState(raw, parentAddress, absentAddress, serialAbove)
}

func parseInterruptedReplacementState(
	raw []byte,
	parentAddress, absentAddress string,
	serialAbove int64,
) (interruptedReplacementStateSnapshot, error) {
	var state struct {
		Serial    int64 `json:"serial"`
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				Attributes struct {
					ID json.RawMessage `json:"id"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return interruptedReplacementStateSnapshot{}, err
	}
	current := interruptedReplacementStateSnapshot{serial: state.Serial}
	var err error
	current.summary, err = interruptedReplacementStateSummary(raw)
	if err != nil {
		return interruptedReplacementStateSnapshot{}, err
	}
	if current.serial <= serialAbove {
		return current, fmt.Errorf("state serial %d has not advanced past %d", current.serial, serialAbove)
	}
	if absentAddress != "" {
		for _, resource := range state.Resources {
			if resource.Module == "" && resource.Mode == "managed" && resource.Type+"."+resource.Name == absentAddress && len(resource.Instances) > 0 {
				return current, fmt.Errorf("state still holds %s", absentAddress)
			}
		}
	}
	if parentAddress == "" {
		return current, nil
	}
	for _, resource := range state.Resources {
		if resource.Module != "" || resource.Mode != "managed" || resource.Type+"."+resource.Name != parentAddress {
			continue
		}
		for _, instance := range resource.Instances {
			var id string
			if json.Unmarshal(instance.Attributes.ID, &id) == nil && id != "" {
				return current, nil
			}
		}
	}
	return current, fmt.Errorf("state has no non-empty id for %s", parentAddress)
}

func logInterruptedReplacementStates(t *testing.T, dir string) {
	t.Helper()
	for _, name := range []string{"terraform.tfstate", "terraform.tfstate.backup"} {
		path := filepath.Join(dir, name)
		readAt := interruptedReplacementLogTime()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Logf("post-kill state event=state.read time=%s path=%q read error=%v", readAt, path, err)
			continue
		}
		summary, err := interruptedReplacementStateSummary(raw)
		if err != nil {
			t.Logf("post-kill state event=state.read time=%s path=%q size=%d summary error=%v", readAt, path, len(raw), err)
			continue
		}
		t.Logf("post-kill state event=state.read time=%s path=%q size=%d %s", readAt, path, len(raw), summary)
	}
}

func interruptedReplacementLogTime() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func interruptedReplacementStateSummary(raw []byte) (string, error) {
	var state struct {
		Serial    int64  `json:"serial"`
		Lineage   string `json:"lineage"`
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				IndexKey   json.RawMessage `json:"index_key"`
				Attributes struct {
					ID json.RawMessage `json:"id"`
				} `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "", err
	}
	var summary strings.Builder
	fmt.Fprintf(&summary, "serial=%d lineage=%q resources=[", state.Serial, state.Lineage)
	first := true
	for _, resource := range state.Resources {
		for _, instance := range resource.Instances {
			if !first {
				summary.WriteString(", ")
			}
			first = false
			address := resource.Type + "." + resource.Name
			if resource.Mode == "data" {
				address = "data." + address
			}
			if resource.Module != "" {
				address = resource.Module + "." + address
			}
			if len(instance.IndexKey) > 0 && string(instance.IndexKey) != "null" {
				var key string
				if json.Unmarshal(instance.IndexKey, &key) == nil {
					address += fmt.Sprintf("[%q]", key)
				} else {
					address += "[" + string(instance.IndexKey) + "]"
				}
			}
			id := instance.Attributes.ID
			if len(id) == 0 {
				id = json.RawMessage("null")
			}
			fmt.Fprintf(&summary, "%s id=%s", address, id)
		}
	}
	summary.WriteByte(']')
	return summary.String(), nil
}

func plannedCreateAddresses(plan string) []string {
	var addresses []string
	for _, line := range strings.Split(plan, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "# ") || !strings.HasSuffix(line, " will be created") {
			continue
		}
		address := strings.TrimPrefix(line, "# ")
		addresses = append(addresses, strings.TrimSuffix(address, " will be created"))
	}
	return addresses
}

const (
	interruptedReplacementCoreFirstHelperEnv       = "K0RDENT_TEST_CORE_FIRST_HELPER"
	interruptedReplacementCoreFirstProviderExitEnv = "K0RDENT_TEST_CORE_FIRST_PROVIDER_EXITS"
)

func TestInterruptedReplacementKillsCoreBeforeProvider(t *testing.T) {
	if !runInterruptedReplacementCoreFirstHelper() {
		return
	}
	t.Parallel()
	for _, providerExits := range []bool{true, false} {
		t.Run(fmt.Sprintf("provider_exits=%t", providerExits), func(t *testing.T) {
			testInterruptedReplacementKillsCoreBeforeProvider(t, providerExits)
		})
	}
}

func runInterruptedReplacementCoreFirstHelper() bool {
	switch os.Getenv(interruptedReplacementCoreFirstHelperEnv) {
	case "core":
		providerHelper := "provider_lingers"
		if os.Getenv(interruptedReplacementCoreFirstProviderExitEnv) == "true" {
			providerHelper = "provider_exits"
		}
		provider := exec.Command(os.Args[0], "-test.run=^TestInterruptedReplacementKillsCoreBeforeProvider$")
		provider.Env = append(os.Environ(), interruptedReplacementCoreFirstHelperEnv+"="+providerHelper)
		if providerHelper == "provider_exits" {
			if _, err := provider.StdinPipe(); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
		if err := provider.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Printf("core-provider-pid=%d\n", provider.Process.Pid)
		for {
			<-time.After(time.Hour)
		}
	case "process_lingers", "provider_lingers":
		for {
			<-time.After(time.Hour)
		}
	case "provider_exits":
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	return os.Getenv(interruptedReplacementCoreFirstHelperEnv) == ""
}

func interruptedReplacementCoreFirstHelperCommand(helper string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedReplacementKillsCoreBeforeProvider$")
	// Keep TestMain from starting a fake server in the helper's process group.
	cmd.Env = append(os.Environ(), "TF_ACC=", interruptedReplacementCoreFirstHelperEnv+"="+helper)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

func testInterruptedReplacementKillsCoreBeforeProvider(t *testing.T, providerExits bool) {
	t.Helper()
	cmd, providerPID, coreExited := startInterruptedReplacementCoreFirstProcesses(t, providerExits)
	killInterruptedReplacementCoreFirst(t, cmd, coreExited, func() {
		if providerExits {
			requireInterruptedReplacementProcessGroupGone(t, cmd.Process.Pid, interruptedReplacementProcessGroupPIDs)
			return
		}
		running, err := pipelineProcessRunning(providerPID)
		if err != nil || !running {
			t.Errorf("provider %d running after Terraform core exited and before the group kill = %t, %v", providerPID, running, err)
		}
	})
}

func startInterruptedReplacementCoreFirstProcesses(t *testing.T, providerExits bool) (*exec.Cmd, int, <-chan struct{}) {
	t.Helper()
	cmd := interruptedReplacementCoreFirstHelperCommand("core")
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%t", interruptedReplacementCoreFirstProviderExitEnv, providerExits))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var providerPID int
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "core-provider-pid=") {
			continue
		}
		providerPID, err = strconv.Atoi(strings.TrimPrefix(line, "core-provider-pid="))
		if err != nil {
			reapInterruptedReplacementCoreFirstHelper(t, cmd)
			t.Fatalf("parse the provider PID: %v", err)
		}
		break
	}
	if providerPID == 0 {
		reapInterruptedReplacementCoreFirstHelper(t, cmd)
		t.Fatalf("read the provider PID: %v", scanner.Err())
	}
	coreExited := make(chan struct{})
	go func() {
		if waitErr := cmd.Wait(); waitErr != nil {
			t.Logf("wait for Terraform core: %v", waitErr)
		}
		close(coreExited)
	}()
	t.Cleanup(func() {
		if killErr := killInterruptedReplacementProcessGroup(cmd.Process.Pid); killErr != nil {
			t.Errorf("kill the core-first helper process group: %v", killErr)
		}
		<-coreExited
	})
	return cmd, providerPID, coreExited
}

func reapInterruptedReplacementCoreFirstHelper(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := killInterruptedReplacementProcessGroup(cmd.Process.Pid); err != nil {
		t.Errorf("kill the core-first helper process group: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Logf("reap core-first helper: %v", err)
	}
}

func TestInterruptedReplacementProcessGroupPIDs(t *testing.T) {
	t.Parallel()
	t.Run("live process", func(t *testing.T) {
		cmd := interruptedReplacementCoreFirstHelperCommand("process_lingers")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { reapInterruptedReplacementCoreFirstHelper(t, cmd) })
		pids, err := interruptedReplacementProcessGroupPIDs(cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(pids, []int{cmd.Process.Pid}) {
			t.Fatalf("process group members = %v, want only %d", pids, cmd.Process.Pid)
		}
	})
	t.Run("zombie", func(t *testing.T) {
		cmd := interruptedReplacementCoreFirstHelperCommand("process_lingers")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() { reapInterruptedReplacementCoreFirstHelper(t, cmd) })
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			zombie, err := acceptanceProcessZombie(pid)
			if err != nil {
				t.Fatalf("inspect child %d: %v", pid, err)
			}
			if zombie {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("child %d never became a zombie", pid)
			}
			<-ticker.C
		}
		pids, err := interruptedReplacementProcessGroupPIDs(pid)
		if err != nil {
			t.Fatal(err)
		}
		if len(pids) != 0 {
			t.Fatalf("zombie group members = %v, want none", pids)
		}
	})
}

func TestInterruptedReplacementPostKillState(t *testing.T) {
	t.Parallel()
	target := networkType + ".test"
	for _, test := range []struct {
		name          string
		state         string
		parentAddress string
		serialAbove   int64
		missingFile   bool
		wantErr       bool
	}{
		{
			name:        "target deleted",
			state:       `{"version":4,"serial":4,"resources":[]}`,
			serialAbove: 3,
		},
		{
			name:          "parent retained",
			state:         `{"version":4,"serial":4,"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"test","instances":[{"attributes":{"id":"owner"}}]}]}`,
			parentAddress: clusterAddr,
			serialAbove:   3,
		},
		{name: "empty state", state: ``, serialAbove: 3, wantErr: true},
		{name: "unreadable state", missingFile: true, serialAbove: 3, wantErr: true},
		{name: "partial JSON", state: `{"version":4,"serial":`, serialAbove: 3, wantErr: true},
		{name: "serial has not advanced", state: `{"version":4,"serial":3,"resources":[]}`, serialAbove: 3, wantErr: true},
		{
			name:        "target binding remains",
			state:       `{"version":4,"serial":4,"resources":[{"mode":"managed","type":"k0rdent_network","name":"test","instances":[{"attributes":{"id":"old-network"}}]}]}`,
			serialAbove: 3,
			wantErr:     true,
		},
		{name: "parent missing", state: `{"version":4,"serial":4,"resources":[]}`, parentAddress: clusterAddr, serialAbove: 3, wantErr: true},
		{
			name:          "parent id missing",
			state:         `{"version":4,"serial":4,"resources":[{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"test","instances":[{"attributes":{"id":null}}]}]}`,
			parentAddress: clusterAddr,
			serialAbove:   3,
			wantErr:       true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "terraform.tfstate")
			if !test.missingFile {
				if err := os.WriteFile(path, []byte(test.state), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := readInterruptedReplacementStateWithIO(path, test.parentAddress, target, test.serialAbove, os.ReadFile)
			if (err != nil) != test.wantErr {
				t.Fatalf("post-kill state read returned %v, want error %t", err, test.wantErr)
			}
		})
	}
}

func TestInterruptedReplacementStateSummary(t *testing.T) {
	t.Parallel()
	raw := []byte(`{
		"serial": 41,
		"lineage": "lineage-7",
		"resources": [{
			"mode": "managed",
			"type": "k0rdent_network",
			"name": "parent",
			"instances": [{
				"attributes": {
					"id": "net-123",
					"client_secret": "do-not-log-this",
					"credentials": {"password": "also-do-not-log-this"}
				}
			}]
		}]
	}`)
	summary, err := interruptedReplacementStateSummary(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`serial=41`, `lineage="lineage-7"`, `k0rdent_network.parent id="net-123"`,
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary doesn't contain %q: %s", want, summary)
		}
	}
	for _, secret := range []string{"client_secret", "credentials", "do-not-log-this", "also-do-not-log-this"} {
		if strings.Contains(summary, secret) {
			t.Errorf("summary contains %q: %s", secret, summary)
		}
	}
	t.Logf("post-kill state path=%q %s", "terraform.tfstate", summary)
}

func readOpenTofuReplacementBinding(path, address string) (bool, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, "summary unavailable: " + err.Error(), err
	}
	summary, err := interruptedReplacementStateSummary(raw)
	if err != nil {
		return false, "summary unavailable: " + err.Error(), err
	}
	var state struct {
		Resources []struct {
			Module    string            `json:"module"`
			Mode      string            `json:"mode"`
			Type      string            `json:"type"`
			Name      string            `json:"name"`
			Instances []json.RawMessage `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return false, "summary unavailable: " + err.Error(), err
	}
	for _, resource := range state.Resources {
		if resource.Type+"."+resource.Name != address {
			continue
		}
		if resource.Module != "" || resource.Mode != "managed" {
			return false, summary, fmt.Errorf("state holds %s with module=%q and mode=%q", address, resource.Module, resource.Mode)
		}
		if len(resource.Instances) == 0 {
			return false, summary, fmt.Errorf("state names %s without an instance", address)
		}
		return true, summary, nil
	}
	return false, summary, nil
}

func TestInterruptedReplacementOpenTofuBinding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		state       string
		want        bool
		wantSummary string
		wantErr     bool
	}{
		{
			name: "binding present",
			state: `{"version":4,"serial":7,"lineage":"lineage-retained","resources":[` +
				`{"mode":"managed","type":"k0rdent_network","name":"test","instances":[{"attributes":{"id":"old-network"}}]}]}`,
			want:        true,
			wantSummary: `serial=7 lineage="lineage-retained"`,
		},
		{
			name: "binding absent after delete",
			state: `{"version":4,"serial":8,"lineage":"lineage-deleted","resources":[` +
				`{"mode":"managed","type":"k0rdent_kubernetes_cluster","name":"parent","instances":[{"attributes":{"id":"owner"}}]}]}`,
			wantSummary: `k0rdent_kubernetes_cluster.parent id="owner"`,
		},
		{
			name: "unexpected target kind",
			state: `{"version":4,"serial":9,"lineage":"lineage-data","resources":[` +
				`{"mode":"data","type":"k0rdent_network","name":"test","instances":[{"attributes":{"id":"other-network"}}]}]}`,
			wantSummary: `serial=9 lineage="lineage-data"`,
			wantErr:     true,
		},
		{
			name: "target has no instances",
			state: `{"version":4,"serial":10,"lineage":"lineage-empty","resources":[` +
				`{"mode":"managed","type":"k0rdent_network","name":"test","instances":[]}]}`,
			wantSummary: `serial=10 lineage="lineage-empty"`,
			wantErr:     true,
		},
		{
			name:        "unreadable state",
			state:       `{"version":4,"serial":`,
			wantSummary: "summary unavailable",
			wantErr:     true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "terraform.tfstate")
			if err := os.WriteFile(path, []byte(test.state), 0o600); err != nil {
				t.Fatal(err)
			}
			got, summary, err := readOpenTofuReplacementBinding(path, networkType+".test")
			if (err != nil) != test.wantErr {
				t.Fatalf("read binding returned error %v, want error %t", err, test.wantErr)
			}
			if got != test.want {
				t.Errorf("binding present = %t, want %t", got, test.want)
			}
			if !strings.Contains(summary, test.wantSummary) {
				t.Errorf("state summary %q doesn't contain %q", summary, test.wantSummary)
			}
		})
	}
}

func requireUnboundReplacement(t *testing.T, c *cliRun, address string) {
	t.Helper()
	out, code := c.runCode("state", "list")
	if code != 0 && strings.Contains(out, "No state file was found") {
		return
	}
	if code != 0 || slices.Contains(strings.Fields(out), address) {
		t.Fatalf("expected %s to be absent from state, got exit %d:\n%s", address, code, out)
	}
}
