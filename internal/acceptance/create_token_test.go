package acceptance

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func createTokenConfig(name, region string) string {
	scoped := ""
	if region != "" {
		scoped = fmt.Sprintf("  region = %q\n", region)
	}
	return `
variable "create_token" {
  type      = string
  ephemeral = true
}
` + importedFailed(name, createsSlowly, scoped+"  create_token = var.create_token\n  timeouts { create = \"10m\" }\n")
}

func killAfterAcceptedCreate(t *testing.T, c *cliRun, name string, signal os.Signal) string {
	t.Helper()
	return killCreateWhen(t, c, func() bool {
		status, _, err := readFake(clusterAPIPath(name))
		return err == nil && status == http.StatusOK
	}, signal)
}

func killCreateWhen(t *testing.T, c *cliRun, ready func() bool, signal os.Signal) string {
	t.Helper()
	c.must("plan", "-out=create.tfplan")
	apply := c.command("apply", "-no-color", "create.tfplan")
	var out bytes.Buffer
	apply.Stdout, apply.Stderr = &out, &out
	if err := apply.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if apply.ProcessState == nil {
			if err := apply.Process.Kill(); err != nil {
				t.Errorf("stopping the apply: %v", err)
			}
			if err := apply.Wait(); err == nil {
				t.Error("the stopped apply exited cleanly")
			}
		}
	}()
	if !testwait.Within(t.Context(), 2*time.Minute, 20*time.Millisecond, ready) {
		t.Fatal("the create did not reach the expected interruption point")
	}
	if err := apply.Process.Signal(signal); err != nil {
		t.Fatal(err)
	}
	if err := apply.Wait(); err == nil {
		t.Fatalf("apply completed despite %s:\n%s", signal, out.String())
	}
	return out.String()
}

func TestAccKubernetesClusterCreateTokenAdoptsAfterLostRunner(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, mode := range []string{"saved-plan", "fresh-plan", "failed-cluster"} {
		t.Run(mode, func(t *testing.T) {
			name, token := "acc-lost-runner-"+mode, "lost-runner-token"
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			c.addEnv("TF_VAR_create_token", token)
			config := createTokenConfig(name, "")
			if mode == "failed-cluster" {
				config = strings.Replace(config, createsSlowly, createsSlowly+" "+createFails, 1)
			}
			c.write(config)
			killAfterAcceptedCreate(t, c, name, os.Kill)
			requireNoManagedState(t, c)
			uid := fakeUID(t, path)
			if got := fakeTags(t, path)[createTokenKey]; got != token {
				t.Fatalf("accepted create's token = %q, want %q", got, token)
			}
			plan, state, posts := "create.tfplan", "active", 1
			unchanged := clusterWrites(t, path)
			creates := countRequests(t, http.MethodPost, clusterCollection)
			switch mode {
			case "fresh-plan":
				plan = "again.tfplan"
				out := c.must("plan", "-out="+plan)
				mustSay(t, "fresh plan", out, "answers 409", "the token still matches", "records its UID")
				mustNotSay(t, "fresh plan", out, "already exists")
			case "failed-cluster":
				awaitFakeState(t, path, "failed")
				out, code := c.runCode("apply", "create.tfplan")
				if code != 1 {
					t.Fatalf("claiming a failed create without keep exited %d:\n%s", code, out)
				}
				mustSay(t, "failed token claim", out, `on_create_timeout = "keep"`)
				requireNoManagedState(t, c)
				c.write(strings.Replace(config, "  create_token =", keepCreate+"  adopt_only = true\n  create_token =", 1))
				creates = countRequests(t, http.MethodPost, clusterCollection)
				plan, state, posts = "again.tfplan", "failed", 0
				mustSay(t, "failed adoption plan", c.must("plan", "-out="+plan), "sends no create request")
			}
			out := c.must("apply", plan)
			if mode == "failed-cluster" {
				mustSay(t, "failed adoption", out, "No create request was sent")
			} else {
				mustSay(t, "lost-runner adoption", out, "its create token matches")
				c.must("plan", "-detailed-exitcode")
			}
			if got := assertCreateOutcome(t, c, name, state, false); got != uid {
				t.Fatalf("adopted UID %q, want original %q", got, uid)
			}
			unchanged("lost-runner recovery")
			creates(posts)
		})
	}
}

func TestAccKubernetesClusterCreateTokenDestroyLeavesAReusedName(t *testing.T) {
	t.Parallel()
	const name = "acc-token-adopted-reused"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	uid := seedCluster(t, clusterCollection, name, "acceptance", outcomeToken, "active")
	c.write(createOutcomeConfig(name, "acceptance", keepCreate+"  adopt_only = true\n"))
	c.must("apply", "-auto-approve")
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-destroy", "-out=destroy.tfplan")
	replacement := replaceSeededCluster(t, name, "other-token")
	if replacement == uid {
		t.Fatal("the replacement reused the adopted UID")
	}
	unchanged := clusterWrites(t, path)
	c.must("apply", "destroy.tfplan")
	requireNoManagedState(t, c)
	unchanged("destroy over a reused name")
	if got := fakeUID(t, path); got != replacement {
		t.Fatalf("replacement UID = %q, want %q", got, replacement)
	}
}

func TestAccKubernetesClusterCreateTokenChecksProjectAndRegion(t *testing.T) {
	t.Parallel()
	const token = "scoped-token"
	for _, scope := range []string{"id", "project", "region"} {
		t.Run(scope, func(t *testing.T) {
			name := "acc-token-scope-" + scope
			collection, other, region := clusterCollection, name, ""
			switch scope {
			case "id":
				other += "-other"
			case "project":
				collection = strings.Replace(collection, "/demo/", "/example/", 1)
			case "region":
				region = "us-east-1"
			}
			otherPath := collection + "/" + other
			c := newCLIRun(t)
			uid := seedCluster(t, collection, other, "acceptance", token, "active")
			c.addEnv("TF_VAR_create_token", token)
			c.write(strings.Replace(createTokenConfig(name, region), createsSlowly, "acceptance", 1))
			unchanged := clusterWrites(t, otherPath)
			if scope == "region" {
				out, code := c.runCode("plan")
				if code != 1 {
					t.Fatalf("plan in the wrong region exited %d:\n%s", code, out)
				}
				mustSay(t, "region refusal", out, "another region", `region is "us-east-1"`, accRegion)
				requireNoManagedState(t, c)
			} else {
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				c.must("apply", "-auto-approve")
				if got := assertCreateOutcome(t, c, name, "active", false); got == uid {
					t.Fatalf("adopted the out-of-scope UID %q", got)
				}
			}
			unchanged("scoped lookup")
			if got := fakeUID(t, otherPath); got != uid {
				t.Fatalf("out-of-scope UID changed from %q to %q", uid, got)
			}
		})
	}
}

func TestAccKubernetesClusterCreateTokenInterruptKeepsTheCluster(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	for _, mode := range []string{"keep", "token", "default"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-create-interrupted-" + mode
			c := newCLIRun(t)
			recorder := newPipelineRecorder(t, endpoint)
			c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			c.destroyOnCleanup()
			switch mode {
			case "keep":
				c.write(importedFailed(name, createsSlowly, keepCreate))
			case "token":
				c.addEnv("TF_VAR_create_token", "interrupt-token")
				c.write(createTokenConfig(name, ""))
			default:
				c.write(importedFailed(name, createsSlowly, ""))
			}
			out := killCreateWhen(t, c, func() bool {
				return observedClusterCreatePoll(recorder.snapshot(), clusterAPIPath(name))
			}, syscall.SIGTERM)
			if mode == "default" {
				assertTaintedClusterUID(t, c, clusterAPIPath(name))
				return
			}
			mustSay(t, "interrupted apply", out, "The run was interrupted while the cluster was")
			assertCreateOutcome(t, c, name, "creating", false)
		})
	}
}

// The first successful read after the create response shows that the
// provider entered the wait before Terraform receives the graceful signal.
func observedClusterCreatePoll(requests []pipelineRequest, path string) bool {
	accepted := false
	for _, req := range requests {
		if req.method == http.MethodPost && req.path == clusterCollection && req.status == http.StatusCreated {
			accepted = true
		}
		if accepted && req.method == http.MethodGet && req.path == path && req.status == http.StatusOK {
			return true
		}
	}
	return false
}

// Terraform validates a cluster's `id` again at apply, once a value unknown at
// plan is known. One that resolves to "" is refused there, so Create never
// sees an empty id and sends no create under a generated one.
func TestAccAClusterIDEmptyAtApplyIsRefusedBeforeCreate(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	c := newCLIRun(t)
	c.write(`
resource "terraform_data" "id" {}
` + strings.Replace(clusterConfig("unknown-at-plan", 1), `"unknown-at-plan"`, "substr(terraform_data.id.id, 0, 0)\n"+keepCreate, 1))
	mustSay(t, "plan", c.must("plan", "-out=create.tfplan"), "id = (known after apply)")
	creates := countRequests(t, http.MethodPost, clusterCollection)
	out, code := c.runCode("apply", "create.tfplan")
	if code != 1 {
		t.Fatalf("the apply with an empty id exited %d:\n%s", code, out)
	}
	mustSay(t, "apply", out, "Not a valid identifier")
	creates(0)
}

// Terraform resolves a `create_token` unknown at plan before it calls Create,
// so the token is sent in the cluster's tag.
func TestAccACreateTokenUnknownAtPlanIsSentKnown(t *testing.T) {
	t.Parallel()
	const name = "acc-token-unknown-at-plan"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	c.write(`
resource "terraform_data" "token" {}
output "token" { value = terraform_data.token.id }
` + strings.Replace(clusterConfig(name, 1), "  display_name", "  create_token = terraform_data.token.id\n  display_name", 1))
	c.must("plan", "-out=create.tfplan")
	c.must("apply", "create.tfplan")
	token := strings.TrimSpace(c.must("output", "-raw", "token"))
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; token == "" || got != token {
		t.Fatalf("the cluster's token tag = %q, want %q", got, token)
	}
}
