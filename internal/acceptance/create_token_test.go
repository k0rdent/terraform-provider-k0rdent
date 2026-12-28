package acceptance

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	tfjson "github.com/hashicorp/terraform-json"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func createTokenConfig(name, region, markers, options string) string {
	scoped := ""
	if region != "" {
		scoped = fmt.Sprintf("  region = %q\n", region)
	}
	return `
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
			plan, state := "create.tfplan", "active"
			noWrites := clusterWrites(t, path)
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
					t.Fatalf("taking over a failed create exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "failed takeover", out, "The cluster's create failed", "the next plan replaces it")
				if got := assertCreateOutcome(t, c, name, "failed", true); got != uid {
					t.Fatalf("the tainted row has UID %q, want %q", got, uid)
				}
				// Keeping the failed cluster requires an explicit setting.
				c.must("untaint", clusterAddr)
				c.write(createTokenConfig(name, "", markers, "  on_failed = \"keep\"\n"))
				plan, state = "again.tfplan", "failed"
				c.must("plan", "-out="+plan)
			}
			out := c.must("apply", plan)
			if mode != "failed-cluster" {
				mustSay(t, "lost-runner adoption", out, "its create token matches")
			}
			c.must("plan", "-detailed-exitcode")
			if got := assertCreateOutcome(t, c, name, state, false); got != uid {
				t.Fatalf("adopted UID %q, want original %q", got, uid)
			}
			noWrites("lost-runner recovery")
			if got := fakeTags(t, path); !maps.Equal(got, tags) {
				t.Errorf("tags after recovery = %v, want %v", got, tags)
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
	unknownAfterApply(clusterAddr, "create_token_digest").CheckPlan(t.Context(), plancheck.CheckPlanRequest{Plan: plan}, &checked)
	if checked.Error != nil {
		t.Fatal(checked.Error)
	}
	c.must("apply", "create.tfplan")
	token := strings.TrimSpace(c.must("output", "-raw", "token"))
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; token == "" || got != token {
		t.Fatalf("the cluster's token tag = %q, want %q", got, token)
	}
}

// A replacement without a token is a new cluster. It neither finds the first one
// by its token nor carries that token on.
func TestAccCluster_TokenlessReplacementIsANewCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the test creates and replaces a cluster")
	const first, second, token = "acc-tokenless-first", "acc-tokenless-second", "tokenless-test-token"
	c := newCLIRun(t)
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	c.write(strings.Replace(clusterConfig(first, 1), "  display_name", "  create_token = \""+token+"\"\n  display_name", 1))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := c.holds(clusterAddr, clusterAPIPath(first))
	if got := fakeTags(t, clusterAPIPath(first))[createTokenKey]; got != token {
		t.Fatalf("the first cluster's token = %q, want %q", got, token)
	}
	c.write(strings.Replace(clusterConfig(second, 1), "\n}\n", "\n\n  allow_replace = true\n}\n", 1))
	c.must("plan", "-out=replace.tfplan")
	requireTokenlessReplacement(t, parsePlan(t, c.must("show", "-json", "replace.tfplan")))

	mark := recorder.mark()
	c.must("apply", "replace.tfplan")
	made := assertCreateOutcome(t, c, second, "active", false)
	if made == uid || made != fakeUID(t, clusterAPIPath(second)) {
		t.Errorf("the replacement recorded UID %q, the first cluster had %q", made, uid)
	}
	if got := fakeTags(t, clusterAPIPath(second))[createTokenKey]; got == token {
		t.Errorf("the replacement carries the first cluster's token %q", got)
	}
	writes := map[string]int{}
	for _, row := range recorder.snapshot()[mark:] {
		if row.method != http.MethodGet && strings.HasPrefix(row.path, clusterCollection) {
			writes[row.method+" "+row.path]++
		}
	}
	if want := map[string]int{"POST " + clusterCollection: 1, "DELETE " + clusterAPIPath(first): 1}; !maps.Equal(writes, want) {
		t.Errorf("the replacement sent %v, want %v", writes, want)
	}
	c.must("plan", "-detailed-exitcode")
}

func requireTokenlessReplacement(t *testing.T, plan *tfjson.Plan) {
	t.Helper()
	for _, change := range plan.ResourceChanges {
		if change.Address != clusterAddr || !change.Change.Actions.Replace() {
			continue
		}
		before, beforeOK := change.Change.Before.(map[string]any)
		after, afterOK := change.Change.After.(map[string]any)
		if !beforeOK || !afterOK || before["create_token_digest"] == nil {
			t.Fatal("the plan should show the first cluster's token digest")
		}
		if after["create_token_digest"] == before["create_token_digest"] {
			t.Fatal("the tokenless replacement keeps the first cluster's token digest")
		}
		return
	}
	t.Fatal("the changed cluster ID should plan a replacement")
}
