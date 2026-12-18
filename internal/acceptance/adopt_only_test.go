package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"
)

func adoptOnlyConfig() string {
	return fmt.Sprintf(`
terraform {
  required_providers {
    k0rdent = { source = "k0rdent/k0rdent" }
  }
}

variable "adopt_only" {
  type    = bool
  default = false
}

variable "cluster_id" {
  type = string
}

variable "region" {
  type    = string
  default = null
}

variable "project" {
  type    = string
  default = null
}

variable "create_token" {
  type      = string
  ephemeral = true
}

data %[2]q "recovery" {
  count   = var.adopt_only ? 1 : 0
  id      = var.cluster_id
  region  = var.region
  project = var.project
}

locals {
  adoptees = var.adopt_only ? {
    for cluster in data.%[2]s.recovery[0].clusters : cluster.id => cluster
    } : {
    (var.cluster_id) = {
      id      = var.cluster_id
      region  = var.region
      project = var.project
    }
  }
}

import {
  for_each = var.adopt_only ? local.adoptees : {}
  to       = %[1]s.test[each.key]
  identity = {
    id      = each.key
    region  = each.value.region
    project = each.value.project
  }
}

resource %[1]q "test" {
  for_each          = local.adoptees
  id                = each.key
  region            = each.value.region
  project           = each.value.project
  cluster_type      = %[3]q
  adopt_only        = var.adopt_only
  create_token      = var.create_token
  on_create_timeout = "keep"
  display_name      = "acceptance"
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 2 }
  }
  timeouts {
    create = "10m"
  }
  lifecycle {
    postcondition {
      condition     = var.adopt_only || self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
}
`, clusterType, clusterType+"s", clusterTypeRef)
}

func TestTheAdoptOnlyGuideUsesTheTestedModule(t *testing.T) {
	fakeOnly(t, "it compares the guide's HCL with the module as the fake's names fill it in")
	t.Parallel()
	doc, err := os.ReadFile("../../templates/guides/import.md.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(doc), strings.TrimSpace(adoptOnlyConfig())) {
		t.Fatal("the guide's adopt-only HCL differs from the module the acceptance tests execute")
	}
	for page, promises := range map[string][]string{
		"guides/import.md": {
			"A create kept after a timeout or unconfirmed read can fail later.",
			"The next plan proposes an in-place update.",
			"The following plan calls for replacement.",
			"A readback that answers another UID or none warns the same way",
		},
		"resources/kubernetes_cluster.md": {
			"operation completion time", "missing execution ID or completion time",
			"Terraform's own `-replace` and taint-driven replacement are outside that guard",
			"A create kept after a timeout or unconfirmed read can fail later.",
			"The next plan proposes an in-place update.",
			"A subsequent plan calls for replacement.",
			"a read that answers another UID or none, which is never recorded as a failure",
		},
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", page))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		for _, promise := range promises {
			if !strings.Contains(text, promise) {
				t.Errorf("%s doesn't say %q", page, promise)
			}
		}
	}
}

func adoptWorkspace(t *testing.T, name, token string) *cliRun {
	t.Helper()
	c := newCLIRun(t)
	c.addEnv("TF_VAR_adopt_only", "true")
	c.addEnv("TF_VAR_cluster_id", name)
	c.addEnv("TF_VAR_create_token", token)
	writeFile(t, filepath.Join(c.dir, "main.tf"), adoptOnlyConfig())
	return c
}

func countRequests(t *testing.T, method, path string) func(int) {
	t.Helper()
	fakeOnly(t, countsServed)
	before, err := fakeServed(method, path)
	if err != nil {
		t.Fatal(err)
	}
	return func(want int) {
		t.Helper()
		got, err := fakeServed(method, path)
		if err != nil || got-before != want {
			t.Errorf("fake served %d new %s %s requests, want %d: %v", got-before, method, path, want, err)
		}
	}
}

func seedCluster(t *testing.T, collection, name, display, token, state string) string {
	t.Helper()
	path := collection + "/" + name
	t.Cleanup(func() { cancelAndRemoveClusterFromFake(t, path) })
	tags := ""
	if token != "" {
		tags = fmt.Sprintf(`,"tags":{%q:%q}`, createTokenKey, token)
	}
	if err := postFake(collection, fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"`+accWorkerPool+`","nodeCount":2}]%s}`,
		name, clusterTypeRef, display, tags)); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, state)
	return fakeUID(t, path)
}

func requireAdopteeCount(t *testing.T, c *cliRun, want string) {
	t.Helper()
	if count := c.must("output", "-raw", "adoptee_count"); strings.TrimSpace(count) != want {
		t.Fatalf("data source returned %q clusters, want %s", count, want)
	}
}

var adopteeCountOutput = fmt.Sprintf(`
output "adoptee_count" {
  value = var.adopt_only ? length(data.%ss.recovery[0].clusters) : 0
}
`, clusterType)

func TestAccCluster_AdoptOnlyAbsentIsNoop(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-adopt-only-absent"
	c := adoptWorkspace(t, name, "adopt-absent-token")
	writeFile(t, filepath.Join(c.dir, "adoptee_count.tf"), adopteeCountOutput)
	creates := countRequests(t, http.MethodPost, clusterCollection)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	requireNoManagedState(t, c)
	requireAdopteeCount(t, c, "0")
	creates(0)
}

func TestAccCluster_AdoptOnlyMatchAndFlipBack(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name, token = "acc-adopt-only-match", "adopt-match-token"
	c := adoptWorkspace(t, name, token)
	path := clusterAPIPath(name)
	uid := seedCluster(t, clusterCollection, name, "acceptance", token, "active")
	writeFile(t, filepath.Join(c.dir, "adoptee_count.tf"), adopteeCountOutput)
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	requireAdopteeCount(t, c, "1")
	c.must("plan", "-detailed-exitcode")
	unchanged("adoption")

	c.addEnv("TF_VAR_adopt_only", "false")
	c.must("plan", "-out=normal.tfplan")
	c.must("apply", "normal.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-detailed-exitcode")
	creates(0)
}

func TestAccCluster_AdoptOnlyRefusesWrongProvenance(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, tc := range []struct {
		name, candidate, want string
		posts                 int
	}{
		{"missing", "", "carries no create token", 0},
		{"different", "another-token", "create token differs", 0},
		{"normal-missing", "", "carries no create token", 0},
		{"normal-different", "another-token", "does not exactly match", 1},
		{"no-keep", "wanted-token", "Adopt-only requires keeping failed creates", 0},
		{"allow-replace", "another-token", "different provenance", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-adopt-only-refused-" + tc.name
			path := clusterAPIPath(name)
			const token = "wanted-token"
			c := adoptWorkspace(t, name, token)
			uid := seedCluster(t, clusterCollection, name, "acceptance", tc.candidate, "active")
			args := []string{"plan", "-out=refused.tfplan"}
			switch tc.name {
			case "no-keep":
				withoutKeep := strings.Replace(adoptOnlyConfig(), keepCreate, "", 1)
				writeFile(t, filepath.Join(c.dir, "main.tf"), string(hclwrite.Format([]byte(withoutKeep))))
			case "allow-replace":
				c.write(importedFailed(name, "acceptance", keepCreate+"  adopt_only = true\n  allow_replace = true\n  create_token = \""+token+"\"\n"))
				args = []string{"apply", "-auto-approve"}
			case "normal-missing", "normal-different":
				c.write(createTokenConfig(name, "", createsSlowly, ""))
				args = []string{"apply", "-auto-approve"}
			}
			creates := countRequests(t, http.MethodPost, clusterCollection)
			unchanged := clusterWrites(t, path)
			out, code := c.runCode(args...)
			if code != 1 {
				t.Fatalf("%v exited %d, want refusal:\n%s", args, code, out)
			}
			mustSay(t, "provenance refusal", out, tc.want)
			requireNoManagedState(t, c)
			unchanged("provenance refusal")
			creates(tc.posts)
			if got := fakeUID(t, path); got != uid {
				t.Fatalf("refused UID changed from %s to %s", uid, got)
			}
		})
	}
}

func replaceSeededCluster(t *testing.T, name, token string) string {
	t.Helper()
	path := clusterAPIPath(name)
	if status, body, err := callFake(http.MethodDelete, path); err != nil || status >= 300 {
		t.Fatalf("delete original: %d %s %v", status, body, err)
	}
	awaitFakeGone(t, path)
	return seedCluster(t, clusterCollection, name, "replacement", token, "active")
}

func TestAccCluster_AdoptOnlyRefusesChangedAfterPlan(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, change := range []string{"provenance", "replacement"} {
		t.Run(change, func(t *testing.T) {
			name, token := "acc-adopt-only-changed-"+change, "token-before-plan"
			path := clusterAPIPath(name)
			c := adoptWorkspace(t, name, token)
			uid := seedCluster(t, clusterCollection, name, "acceptance", token, "active")
			c.must("plan", "-out=adopt.tfplan")
			after := uid
			if change == "replacement" {
				after = replaceSeededCluster(t, name, "different-after-plan")
				if after == uid {
					t.Fatal("the replacement reused the original UID")
				}
			} else if err := patchFake(path, fmt.Sprintf(`{"tags":{%q:"different-after-plan"}}`, createTokenKey)); err != nil {
				t.Fatal(err)
			}
			creates := countRequests(t, http.MethodPost, clusterCollection)
			unchanged := clusterWrites(t, path)
			for _, args := range [][]string{{"apply", "adopt.tfplan"}, {"plan"}, {"destroy", "-auto-approve"}} {
				out, code := c.runCode(args...)
				if code != 1 {
					t.Fatalf("%v exited %d, want refusal:\n%s", args, code, out)
				}
				if args[0] == "apply" {
					mustSay(t, "saved apply", out, "No create or delete was sent", "leaves the imported row for the old UID in state")
				} else {
					mustSay(t, args[0], out, "create_token")
				}
				assertClusterInstance(t, c, uid, "active", false)
			}
			unchanged("changed candidate")
			creates(0)
			if got := fakeUID(t, path); got != after {
				t.Fatalf("candidate UID changed from %s to %s", after, got)
			}
		})
	}
}

func TestAccCluster_AdoptOnlyKeepsAnEarlierPinOutOfTheDeleteFlow(t *testing.T) {
	t.Parallel()
	const name = "acc-adopt-only-earlier-pin"
	c := adoptWorkspace(t, name, "adopt-earlier-pin-token")
	c.addEnv("TF_VAR_adopt_only", "false")
	path := clusterAPIPath(name)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	config := strings.Replace(adoptOnlyConfig(), clusterTypeRef+`"`, clusterTypeV2+`"`, 1)
	config = strings.Replace(config, "  timeouts {", "  storage_ceiling_gib = 100\n  timeouts {", 1)
	writeFile(t, filepath.Join(c.dir, "main.tf"), config)
	c.must("apply", "-auto-approve")
	uid := fakeUID(t, path)
	config = strings.NewReplacer(clusterTypeV2, versionOne, `display_name      = "acceptance"`, `display_name      = "ignored rename"`,
		"node_count = 2", "node_count = 1", "storage_ceiling_gib = 100", "storage_ceiling_gib = 50").Replace(config)
	writeFile(t, filepath.Join(c.dir, "main.tf"), config)
	c.addEnv("TF_VAR_adopt_only", "true")
	unchanged := clusterWrites(t, path)
	out := c.must("plan", "-out=adopt.tfplan")
	mustSay(t, "adopt plan", out, "keeps the platform value for `cluster_type`", "keeps the platform value for `display_name`",
		"keeps the platform value for `node_pool`", "keeps the platform value for `storage_ceiling_gib`")
	c.must("apply", "adopt.tfplan")
	shown := c.must("show")
	mustSay(t, "adopted state", shown, clusterTypeV2)
	mustNotSay(t, "adopted state", shown, versionOne, "ignored rename")
	assertClusterInstance(t, c, uid, "active", false)
	unchanged("adopt plan and apply")
	c.must("plan", "-destroy", "-out=destroy.tfplan")
	c.must("apply", "destroy.tfplan")
	requireNoManagedState(t, c)
	awaitFakeGone(t, path)
}

func TestAccCluster_AdoptOnlyRecordsACreatingClusterBeforeDestroy(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-adopt-only-still-creating"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	c.write(createOutcomeConfig(name, neverSettles, keepCreate+"  adopt_only = true\n"))
	uid := seedCluster(t, clusterCollection, name, neverSettles, outcomeToken, "creating")
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	assertClusterInstance(t, c, uid, "creating", false)
	unchanged("adopt plan and apply")
	creates(0)
	c.must("plan", "-destroy", "-out=destroy.tfplan")
	out := c.must("apply", "destroy.tfplan")
	mustSay(t, "destroy", out, "Cancelled the cluster's in-flight operation to destroy it")
	awaitFakeGone(t, path)
}
