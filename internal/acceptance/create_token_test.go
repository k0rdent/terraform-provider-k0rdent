package acceptance

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func createTokenConfig(name, region, markers, options string) string {
	scoped := ""
	if region != "" {
		scoped = fmt.Sprintf("  region = %q\n", region)
	}
	// Adopt-only recovery needs an explicit import, including when the
	// runner died before recording a failed create.
	recovery := ""
	if strings.Contains(options, "adopt_only = true") {
		recovery = clusterImportBlock(name)
	}
	return recovery + `
variable "create_token" {
  type      = string
  ephemeral = true
}
` + importedFailed(name, markers, scoped+options+"  create_token = var.create_token\n  timeouts { create = \"10m\" }\n")
}

func killAfterAcceptedCreate(t *testing.T, c *cliRun, name string, signal os.Signal) string {
	t.Helper()
	return killCreateWhen(t, c, func(ctx context.Context) bool {
		status, _, err := readFakeContext(ctx, clusterAPIPath(name))
		return err == nil && status == http.StatusOK
	}, signal)
}

func killCreateWhen(t *testing.T, c *cliRun, ready func(context.Context) bool, signal os.Signal) string {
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

func TestAccCluster_CreateTokenAdoptsAfterLostRunner(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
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
			markers := createsSlowly
			if mode == "failed-cluster" {
				markers += " " + createFails
			}
			c.write(createTokenConfig(name, "", markers, ""))
			killAfterAcceptedCreate(t, c, name, os.Kill)
			requireNoManagedState(t, c)
			uid := fakeUID(t, path)
			tags := fakeTags(t, path)
			if got := tags[createTokenKey]; got != token {
				t.Fatalf("accepted create's token = %q, want %q", got, token)
			}
			const receiptTag = "terraform-provider-k0rdent/create-receipt"
			receipt := tags[receiptTag]
			if receipt == "" {
				t.Fatal("the accepted create did not report its receipt")
			}
			plan, state := "create.tfplan", "active"
			patches := 1
			if mode == "failed-cluster" {
				patches = 0
			}
			checkWrites := clusterWrites(t, path, patches)
			creates := countRequests(t, http.MethodPost, clusterCollection)
			switch mode {
			case "fresh-plan":
				plan = "again.tfplan"
				out := c.must("plan", "-out="+plan)
				mustSay(t, "fresh plan", out, "without sending a create request", "the token still matches", "records its UID")
				mustNotSay(t, "fresh plan", out, "already exists")
			case "failed-cluster":
				awaitFakeState(t, path, "failed")
				out, code := c.runCode("apply", "create.tfplan")
				if code != 1 {
					t.Fatalf("claiming a failed create without keep exited %d:\n%s", code, out)
				}
				mustSay(t, "failed token claim", out, `on_create_timeout = "keep"`)
				requireNoManagedState(t, c)
				c.write(createTokenConfig(name, "", markers, keepCreate+"  adopt_only = true\n"))
				creates = countRequests(t, http.MethodPost, clusterCollection)
				plan, state = "again.tfplan", "failed"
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
			checkWrites("lost-runner recovery")
			if got := fakeTags(t, path)[receiptTag]; got == "" || (got != receipt) != (patches != 0) {
				t.Fatalf("receipt after recovery = %q, original %q, expected rotation=%t", got, receipt, patches != 0)
			}
			creates(0)
		})
	}
}

func TestAccCluster_CreateTokenDestroyLeavesAReusedName(t *testing.T) {
	t.Parallel()
	const name = "acc-token-adopted-reused"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	uid := seedCluster(t, clusterCollection, name, "acceptance", outcomeToken, "active")
	c.write(createOutcomeConfig(name, "acceptance", keepCreate+"  adopt_only = true\n"))
	c.must("import", clusterType+".test", accRegion+"/"+accProject+"/"+name)
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-destroy", "-out=destroy.tfplan")
	replacement := replaceSeededCluster(t, name, "other-token")
	if replacement == uid {
		t.Fatal("the replacement reused the adopted UID")
	}
	var unchanged func(string)
	if realAPI {
		recorder := newPipelineRecorder(t, endpoint)
		c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
		start := recorder.mark()
		unchanged = func(step string) {
			if writes := recorder.writesSince(start); len(writes) > 0 {
				t.Errorf("%s sent cluster writes: %v", step, writes)
			}
		}
	} else {
		unchanged = clusterWrites(t, path)
	}
	c.must("apply", "destroy.tfplan")
	requireNoManagedState(t, c)
	unchanged("destroy over a reused name")
	if got := fakeUID(t, path); got != replacement {
		t.Fatalf("replacement UID = %q, want %q", got, replacement)
	}
}

func TestAccCluster_CreateTokenInterruptKeepsTheCluster(t *testing.T) {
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
				c.write(createTokenConfig(name, "", createsSlowly, ""))
			default:
				c.write(importedFailed(name, createsSlowly, ""))
			}
			out := killCreateWhen(t, c, func(context.Context) bool {
				return observedClusterCreatePoll(recorder.snapshot(), clusterAPIPath(name))
			}, syscall.SIGTERM)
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
func TestAccCluster_IDEmptyAtApplyIsRefusedBeforeCreate(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	c := newCLIRun(t)
	c.write(`
resource "terraform_data" "id" {}
` + strings.Replace(clusterConfig("unknown-at-plan", 1), `id           = "unknown-at-plan"`, "id                = substr(terraform_data.id.id, 0, 0)\n"+keepCreate, 1))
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
func TestAccCluster_CreateTokenUnknownAtPlanIsSentKnown(t *testing.T) {
	t.Parallel()
	const name = "acc-token-unknown-at-plan"
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	c.write(`
resource "terraform_data" "token" {}
output "token" { value = terraform_data.token.id }
` + strings.Replace(clusterConfig(name, 1), "  display_name", "  create_token = terraform_data.token.id\n  display_name", 1))
	c.must("plan", "-out=create.tfplan")
	plan := parsePlan(t, c.must("show", "-json", "create.tfplan"))
	var checked plancheck.CheckPlanResponse
	unknownAfterApply(clusterAddr, "create_receipt_digest").CheckPlan(t.Context(), plancheck.CheckPlanRequest{Plan: plan}, &checked)
	if checked.Error != nil {
		t.Fatal(checked.Error)
	}
	c.must("apply", "create.tfplan")
	token := strings.TrimSpace(c.must("output", "-raw", "token"))
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; token == "" || got != token {
		t.Fatalf("the cluster's token tag = %q, want %q", got, token)
	}
}

func TestAccCluster_TokenlessReplacementHasNoReceipt(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the test creates and replaces a cluster")
	const first, second = "acc-receipt-first", "acc-receipt-second"
	const digestOutput = `
output "digest" {
  value = coalesce(k0rdent_kubernetes_cluster.test.create_receipt_digest, "none")
}
`
	c := newCLIRun(t)
	c.write(strings.Replace(clusterConfig(first, 1), "  display_name", "  create_token = \"receipt-test-token\"\n  display_name", 1) + digestOutput)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.heldUID(clusterAddr)
	if digest := strings.TrimSpace(c.must("output", "-raw", "digest")); digest == "none" {
		t.Fatal("the first cluster should have a receipt digest")
	}
	c.write(strings.Replace(clusterConfig(second, 1), "\n}\n", "\n\n  allow_replace = true\n}\n", 1) + digestOutput)
	c.must("plan", "-out=replace.tfplan")
	plan := parsePlan(t, c.must("show", "-json", "replace.tfplan"))
	for _, change := range plan.ResourceChanges {
		if change.Address != clusterAddr || !change.Change.Actions.Replace() {
			continue
		}
		unknown, unknownOK := change.Change.AfterUnknown.(map[string]any)
		after, afterOK := change.Change.After.(map[string]any)
		if !unknownOK || !afterOK || unknown["create_receipt_digest"] == true || after["create_receipt_digest"] != nil {
			t.Fatal("the tokenless replacement should plan a null receipt digest")
		}
		c.must("apply", "replace.tfplan")
		if digest := strings.TrimSpace(c.must("output", "-raw", "digest")); digest != "none" || c.heldUID(clusterAddr) == uid {
			t.Fatalf("the replacement should record a different UID and no digest, got digest %q", digest)
		}
		return
	}
	t.Fatal("the changed cluster ID should plan a replacement")
}
