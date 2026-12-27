package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// timeoutConfig is a slow cluster with the postcondition an unattended
// pipeline uses to reject a create that isn't active yet.
func timeoutConfig(name, createTimeout string, keep bool) string {
	config := slowObject(clusterType, name, createsSlowly, `create = "`+createTimeout+`"`)
	if keep {
		config = strings.Replace(config, "  timeouts {", "  on_create_timeout = \"keep\"\n\n  timeouts {", 1)
	}
	return strings.TrimSuffix(config, "}\n") + `
  lifecycle {
    postcondition {
      condition     = self.state == "active"
      error_message = "The cluster is not active."
    }
  }
}
`
}

type cliInstance struct {
	Status     string `json:"status"`
	Attributes struct {
		ID              string `json:"id"`
		UID             string `json:"uid"`
		State           string `json:"state"`
		OnCreateTimeout string `json:"on_create_timeout"`
		DisplayName     string `json:"display_name"`
		ReceiptDigest   string `json:"create_receipt_digest"`
	} `json:"attributes"`
}

// cliInstance reads one managed instance exactly as Terraform saved it.
func (c *cliRun) cliInstance(addr string) cliInstance {
	c.t.Helper()
	out := c.must("state", "pull")
	var state struct {
		Resources []struct {
			Type      string        `json:"type"`
			Name      string        `json:"name"`
			Instances []cliInstance `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		c.t.Fatalf("state pull isn't JSON: %v\n%s", err, out)
	}
	for _, r := range state.Resources {
		if r.Type+"."+r.Name == addr && len(r.Instances) == 1 {
			return r.Instances[0]
		}
	}
	c.t.Fatalf("no %s in state:\n%s", addr, out)
	return cliInstance{}
}

func TestAccCluster_CreateTimeoutCanKeepTheSameCluster(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, mode := range []string{"creating", "settled", "default", "imported"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-timeout-" + mode
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			creates := countRequests(t, http.MethodPost, clusterCollection)
			keep := mode != "default"
			if !keep {
				c.destroyOnCleanup()
			}
			limit := "1s"
			if mode == "creating" {
				limit = "2s"
			}
			var config string
			args := []string{"apply", "create.tfplan"}
			if mode == "imported" {
				creatingOutside(t, name, createsSlowly, 0)
				config = importedFailed(name, createsSlowly, keepCreate+"  timeouts {\n    create = \"1s\"\n  }\n")
				c.write(config)
				c.must("import", clusterType+".test", name)
				args = []string{"apply", "-auto-approve", "-refresh=false"}
			} else {
				config = timeoutConfig(name, limit, keep)
				c.write(config)
				c.must("plan", "-out=create.tfplan")
			}
			out, code := c.runCode(args...)
			if code != 1 {
				t.Fatalf("timed-out apply exited %d, want 1:\n%s", code, out)
			}
			if !keep {
				mustSay(t, "default timeout", out, "is still being created", "terraform untaint")
				assertTaintedClusterUID(t, c, path)
				creates(1)
				return
			}
			uid := assertCreateOutcome(t, c, name, "creating", false)
			if mode != "imported" {
				mustSay(t, "kept timeout", out, "The cluster is not active")
			}
			if got := c.cliInstance(clusterType + ".test").Attributes.OnCreateTimeout; got != "keep" {
				t.Fatalf("saved timeout policy = %q, want keep", got)
			}
			switch mode {
			case "settled":
				awaitFakeState(t, path, "active")
			case "imported":
				// The matrix counts an import only if a plan keeps its values before refreshing.
				c.must("plan", "-refresh=false", "-out=imported.tfplan")
				c.write(strings.Replace(config, `create = "1s"`, `create = "2m"`, 1))
			}
			out = c.must("plan", "-out=resume.tfplan")
			if mode == "settled" {
				mustSay(t, "settled plan", out, "No changes.")
			} else {
				mustSay(t, "resume plan", out, "0 to add, 1 to change, 0 to destroy")
			}
			c.must("apply", "resume.tfplan")
			assertClusterInstance(t, c, uid, "active", false)
			c.must("plan", "-detailed-exitcode")
			creates(1)
		})
	}
}

func TestAccCluster_OnCreateTimeoutChangesInPlace(t *testing.T) {
	t.Parallel()
	const name = "acc-timeout-policy-update"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	c.write(importedFailed(name, "acceptance", ""))
	c.must("apply", "-auto-approve")
	uid := assertCreateOutcome(t, c, name, "active", false)
	unchanged := clusterWrites(t, path)
	c.write(importedFailed(name, "acceptance", keepCreate))
	mustSay(t, "timeout policy update", c.must("apply", "-auto-approve"), "0 added, 1 changed, 0 destroyed")
	assertClusterInstance(t, c, uid, "active", false)
	if got := c.cliInstance(clusterType + ".test").Attributes.OnCreateTimeout; got != "keep" {
		t.Fatalf("saved timeout policy = %q, want keep", got)
	}
	unchanged("timeout policy update")
	c.must("plan", "-detailed-exitcode")
}

func TestAccCluster_OnCreateTimeoutRefusesAnotherValue(t *testing.T) {
	t.Parallel()
	c := newCLIRun(t)
	c.write(importedFailed("acc-timeout-invalid", "acceptance", "  on_create_timeout = \"delete\"\n"))
	out, code := c.runCode("plan")
	if code != 1 {
		t.Fatalf("an unknown timeout policy exited %d:\n%s", code, out)
	}
	mustSay(t, "invalid policy", out, "on_create_timeout", `"taint"`, `"keep"`)
}
