package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	return seedClusterWith(t, currentAcceptanceAPI(), collection, name, display, token, state)
}

func seedClusterWith(t *testing.T, api acceptanceAPI, collection, name, display, token, state string) string {
	t.Helper()
	uid, err := seedClusterResultWith(t, api, collection, name, display, token, state)
	if err != nil {
		t.Fatal(err)
	}
	return uid
}

func seedClusterResultWith(t *testing.T, api acceptanceAPI, collection, name, display, token, state string) (string, error) {
	t.Helper()
	path := collection + "/" + name
	tags := ""
	if token != "" {
		tags = fmt.Sprintf(`,"tags":{%q:%q}`, createTokenKey, token)
	}
	body := fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"`+accWorkerPool+`","nodeCount":2}]%s}`,
		name, api.clusterType, display, tags)
	skipOnFakeMarker(t, api.real, "cluster seed", body)
	resp, err := api.post(collection, body)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("seed cluster %s answered %d, want 201", path, resp.StatusCode)
	}
	var created platformAnswer
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return "", fmt.Errorf("read the create response for %s: %w", path, err)
	}
	if created.UID == "" {
		return "", fmt.Errorf("create response for %s has no UID", path)
	}
	t.Cleanup(func() { cancelAndRemoveClusterFromFakeWith(t, api, path, created.UID) })
	awaitFakeStateWith(t, api, path, state)
	return created.UID, nil
}

func TestRejectedSeedDoesNotDeleteExistingCluster(t *testing.T) {
	t.Parallel()
	var requests []string
	api := stubClusterSeedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPost && r.URL.Path == clusterCollection {
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	t.Run("rejected create", func(t *testing.T) {
		if _, err := seedClusterResultWith(t, api, clusterCollection, "existing", "acceptance", "", "active"); err == nil {
			t.Fatal("a rejected seed unexpectedly succeeded")
		}
	})
	if !slices.Equal(requests, []string{"POST " + clusterCollection}) {
		t.Errorf("rejected seed sent unexpected requests: %v", requests)
	}
}

func TestSeedCleanupUsesCreateUIDForEveryWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, replacementAt, state string
		writes                     []string
	}{
		{"before first read", "create", "active", nil},
		{"before cleanup", "settled", "active", nil},
		{"after cancellation", "cancel", "creating", []string{"cancel"}},
		{"during delete retries", "delete", "active", []string{"delete"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const original = "original-uid"
			uid := original
			var writes []string
			api := stubClusterSeedAPI(t, func(w http.ResponseWriter, r *http.Request) {
				var write string
				switch r.Method + " " + r.URL.Path {
				case "POST " + clusterCollection:
					w.WriteHeader(http.StatusCreated)
					_, _ = fmt.Fprintf(w, `{"uid":%q}`, original)
					if tc.replacementAt == "create" {
						uid = "replacement-uid"
					}
					return
				case "GET " + clusterAPIPath("seeded"):
					_, _ = fmt.Fprintf(w, `{"uid":%q,"state":%q,"operation":{"executionId":"seed-execution"}}`, uid, tc.state)
					return
				case "POST " + clusterAPIPath("seeded") + "/cancel":
					write = "cancel"
				case "DELETE " + clusterAPIPath("seeded"):
					write = "delete"
				default:
					t.Errorf("unexpected seed request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if uid != original {
					t.Errorf("cleanup attempted %s without the seed UID", write)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				writes = append(writes, write)
				if tc.replacementAt == write {
					uid = "replacement-uid"
				}
				if write == "delete" {
					w.WriteHeader(http.StatusConflict)
				} else {
					w.WriteHeader(http.StatusAccepted)
				}
			})

			t.Cleanup(func() {
				if !slices.Equal(writes, tc.writes) {
					t.Errorf("cleanup writes = %v, want %v", writes, tc.writes)
				}
			})
			if got := seedClusterWith(t, api, clusterCollection, "seeded", "acceptance", "", tc.state); got != original {
				t.Errorf("seed returned UID %q, want the UID from creation", got)
			}
			if tc.replacementAt == "settled" {
				uid = "replacement-uid"
			}
		})
	}
}

func TestSeedCleanupRetriesRead(t *testing.T) {
	t.Parallel()
	const uid = "seed-uid"
	path := clusterAPIPath("seeded")
	var reads, deletes int
	api := stubClusterSeedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			reads++
			switch {
			case reads == 2:
				w.WriteHeader(http.StatusServiceUnavailable)
			case deletes == 2:
				w.WriteHeader(http.StatusNotFound)
			default:
				_, _ = fmt.Fprintf(w, `{"uid":%q,"state":"active"}`, uid)
			}
		case http.MethodDelete:
			deletes++
			if reads == 2 {
				t.Error("cleanup sent a DELETE after an unsuccessful identity read")
			}
			if deletes == 1 {
				w.WriteHeader(http.StatusConflict)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
	})
	cancelAndRemoveClusterFromFakeWith(t, api, path, uid)
	if reads != 4 || deletes != 2 {
		t.Fatalf("cleanup sent %d reads and %d deletes, want 4 and 2", reads, deletes)
	}
}

func TestSeedClusterRunsInRealAPIMode(t *testing.T) {
	t.Parallel()
	const child = "K0RDENT_SEED_REAL_MODE_TEST"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSeedClusterRunsInRealAPIMode$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "TF_ACC=")
		out, err := cmd.CombinedOutput()
		if err != nil || strings.Contains(string(out), "--- SKIP:") {
			t.Fatalf("real-mode seed didn't run to completion: %v\n%s", err, out)
		}
		return
	}

	api := stubClusterSeedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + clusterCollection:
			w.WriteHeader(http.StatusCreated)
			if _, writeErr := w.Write([]byte(`{"uid":"real-seed-uid"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "GET " + clusterAPIPath("seeded"):
			if _, writeErr := w.Write([]byte(`{"uid":"real-seed-uid","state":"active"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "DELETE " + clusterAPIPath("seeded"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	api.real = true
	api.clusterType = "/v1/regions/us-east-1/compute/cluster-types/ct-real"
	api.token = func() (string, error) { return "token", nil }
	if got := seedClusterWith(t, api, clusterCollection, "seeded", "acceptance", "", "active"); got != "real-seed-uid" {
		t.Fatalf("real-mode seed returned UID %q", got)
	}
}

func TestSeedCleanupSurvivesFailedFirstRead(t *testing.T) {
	t.Parallel()
	const child = "K0RDENT_SEED_READ_FAILURE_TEST"
	const cleaned = "cleanup reached the created UID after its first read failed"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSeedCleanupSurvivesFailedFirstRead$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "TF_ACC=")
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "503") || !strings.Contains(string(out), cleaned) {
			t.Fatalf("expected the first read to fail and cleanup to run: %v\n%s", err, out)
		}
		t.Log(cleaned)
		return
	}

	var reads int
	api := stubClusterSeedAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + clusterCollection:
			w.WriteHeader(http.StatusCreated)
			if _, writeErr := w.Write([]byte(`{"uid":"original-uid"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "GET " + clusterAPIPath("seeded"):
			reads++
			if reads == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if _, writeErr := w.Write([]byte(`{"uid":"original-uid","state":"active"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "DELETE " + clusterAPIPath("seeded"):
			t.Log(cleaned)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	seedClusterWith(t, api, clusterCollection, "seeded", "acceptance", "", "active")
}

func stubClusterSeedAPI(t *testing.T, handle http.HandlerFunc) acceptanceAPI {
	t.Helper()
	client := &http.Client{Transport: capacityRoundTrip(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/v1/regions/global/auth/token" {
			if _, writeErr := w.Write([]byte(`{"access_token":"stand-in"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		} else {
			handle(w, r)
		}
		return w.Result(), nil
	})}
	return isolatedAcceptanceAPI("http://seed.invalid", client)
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
	fakeOnly(t, countsServed)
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
	fakeOnly(t, countsServed)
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
	fakeOnly(t, countsServed)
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
	fakeOnly(t, countsServed)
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
