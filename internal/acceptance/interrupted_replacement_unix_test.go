//go:build unix

package acceptance

import (
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
		planImport: true,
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
		planImport:      true,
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
		lookupFirst:     true,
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
		tokenAdvice:     true,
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
		importID:        scopedImport(network) + "/" + id,
		guarded:         true,
		explicitReplace: true,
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
		config: func(_, _ bool) string {
			return fmt.Sprintf("resource %q \"test\" { id = %q }", securityGroupType, id)
		},
	})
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
		importID:        scopedImport("vpc-"+owner) + "/" + id,
		explicitReplace: true,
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
			return strings.Replace(clusterConfig(id, 1), "  node_pool",
				fmt.Sprintf("\n  allow_replace = %t\n  create_token  = %q\n\n  node_pool", allow, token), 1)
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
		tokenAdvice:     true,
		config: func(_, allow bool) string {
			return strings.Replace(clusterConfig(id, 1), "  node_pool",
				fmt.Sprintf("\n  allow_replace = %t\n\n  node_pool", allow), 1)
		},
	})
}

type interruptedReplacement struct {
	address, path, importID string
	guarded                 bool
	explicitReplace         bool
	recovers                bool
	planImport              bool
	lookupFirst             bool
	tokenAdvice             bool
	mismatchedConfig        func(string) string
	config                  func(replacement, allow bool) string
}

func verifyInterruptedReplacement(t *testing.T, test interruptedReplacement) {
	t.Helper()
	fakeOnly(t, "the replacement POST must be held against the local fake")
	collection := test.path[:strings.LastIndex(test.path, "/")]
	gate := newReplacementAdmissionGate(t, collection)
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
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
	mustSay(t, "replacement plan", c.must(args...), "1 to add, 0 to change, 1 to destroy")
	gate.armed.Store(true)
	out, applyErr := c.runWith(c.signalAfter(gate.held, func(cmd *exec.Cmd) {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			t.Errorf("kill the apply process group: %v", err)
			gate.release()
		}
	}), "apply", "-input=false", "-no-color", "replacement.tfplan")
	var exited *exec.ExitError
	if !errors.As(applyErr, &exited) {
		t.Fatalf("expected the killed apply to exit with an error, got %v:\n%s", applyErr, out)
	}
	status, ok := exited.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("apply exit status = %v, want SIGKILL", status)
	}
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
	if underOpenTofu(t) {
		// OpenTofu retains the old binding after the kill. Remove it to also
		// test how the provider recovers when that binding is lost.
		mustSay(t, "retained OpenTofu binding", c.must("state", "list"), test.address)
		c.must("state", "rm", test.address)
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
		mustSay(t, fmt.Sprintf("retry plan with allow_replace=%t", allow), plan, "1 to add, 0 to change, 0 to destroy")
		if !test.recovers && test.planImport {
			mustSay(t, "retry plan import command", plan, "terraform import <address> "+test.importID)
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
		want := int32(1)
		if test.lookupFirst {
			want = 0
		} else {
			mustSay(t, "retry apply", retryOut, "answered 409")
		}
		if got := gate.posts.Load() - posts; got != want {
			t.Fatalf("retry sent %d create requests, want %d", got, want)
		}
		if got := replacementStoredUID(t, test.path, http.StatusOK); got != uid {
			t.Fatalf("recovery changed the replacement UID from %q to %q", uid, got)
		}
		mustSay(t, "settled plan", c.must("plan", "-detailed-exitcode"), "No changes.")
		return
	}
	c.write(test.config(true, true))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("retry apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "retry apply", out, "409 Conflict", "terraform import <address> "+test.importID)
	if test.tokenAdvice {
		mustSay(t, "retry apply", out, "`create_token` was set before the first apply")
	}
	requireUnboundReplacement(t, c, test.address)
	if got := replacementStoredUID(t, test.path, http.StatusOK); got != uid {
		t.Fatalf("retry changed the replacement UID from %q to %q", uid, got)
	}
	c.must("import", test.address, test.importID)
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
