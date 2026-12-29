package acceptance

import (
	"context"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func adoptOnlyConfig() string {
	return testutil.AdoptOnlyConfig(clusterType, clusterTypeRef, accWorkerPool)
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
	api.token = func(context.Context) (string, error) { return "token", nil }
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

func TestAccCluster_AdoptOnlyAbsentIsNoop(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	const name = "acc-adopt-only-absent"
	c := adoptWorkspace(t, name, "adopt-absent-token")
	creates := countRequests(t, http.MethodPost, clusterCollection)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	assertClusterInstance(t, c, "", "", false)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
	creates(0)
}

func TestAccCluster_AdoptOnlyMatchAndFlipBack(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, countsServed)
	const name, token = "acc-adopt-only-match", "adopt-match-token"
	c := adoptWorkspace(t, name, token)
	path := clusterAPIPath(name)
	uid := seedCluster(t, clusterCollection, name, "acceptance", token, "active")
	creates := countRequests(t, http.MethodPost, clusterCollection)
	unchanged := clusterWrites(t, path)
	c.must("plan", "-out=adopt.tfplan")
	c.must("apply", "adopt.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-detailed-exitcode")
	unchanged("adoption")

	c.addEnv("TF_VAR_adopt_only", "false")
	c.must("plan", "-out=normal.tfplan")
	c.must("apply", "normal.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	c.must("plan", "-detailed-exitcode")
	creates(0)
}

// TestAccCluster_AdoptOnlyRefusesWrongProvenance checks that `adopt_only` reads
// the cluster without writing to it and records an empty row if ownership can't
// be verified. An ordinary create would fail.
func TestAccCluster_AdoptOnlyRefusesWrongProvenance(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, countsServed)
	const token = "wanted-token"
	for _, tc := range []struct {
		name, candidate, want string
		refused               bool
	}{
		{"missing", "", "carries no create token", false},
		{"different", "another-token", "create token does not exactly match", false},
		{"normal-missing", "", "carries no create token", true},
		{"normal-different", "another-token", "does not exactly match", true},
		{"no-keep", "another-token", "create token does not exactly match", false},
		{"allow-replace", "another-token", "create token does not exactly match", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-adopt-only-refused-" + tc.name
			path := clusterAPIPath(name)
			c := adoptWorkspace(t, name, token)
			uid := seedCluster(t, clusterCollection, name, "acceptance", tc.candidate, "active")
			switch tc.name {
			case "no-keep":
				withoutKeep := formatHCL(strings.Replace(adoptOnlyConfig(), keepCreate, "", 1))
				writeFile(t, filepath.Join(c.dir, "main.tf"), withoutKeep)
			case "allow-replace":
				c.write(importedFailed(name, "acceptance", keepCreate+"  adopt_only = true\n  allow_replace = true\n  create_token = \""+token+"\"\n"))
			case "normal-missing", "normal-different":
				c.write(createTokenConfig(name, "", createsSlowly, ""))
			}
			creates := countRequests(t, http.MethodPost, clusterCollection)
			unchanged := clusterWrites(t, path)
			out, code := c.runCode("apply", "-auto-approve")
			mustSay(t, "provenance", out, tc.want)
			if (code != 0) != tc.refused {
				t.Fatalf("apply exited %d, want refused = %t:\n%s", code, tc.refused, out)
			}
			if !tc.refused {
				assertClusterInstance(t, c, "", "", false)
				c.must("destroy", "-auto-approve")
			}
			requireNoManagedState(t, c)
			unchanged("a cluster of another configuration")
			creates(0)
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

// The apply reads the cluster again. If the plan's cluster isn't this
// configuration's any more, it records an empty row, and the teardown leaves the
// cluster alone.
func TestAccCluster_AdoptOnlyRefusesChangedAfterPlan(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, countsServed)
	for _, change := range []string{"provenance", "replacement"} {
		t.Run(change, func(t *testing.T) {
			name, token := "acc-adopt-only-changed-"+change, "token-before-plan"
			path := clusterAPIPath(name)
			c := adoptWorkspace(t, name, token)
			uid := seedCluster(t, clusterCollection, name, "acceptance", token, "active")
			mustSay(t, "adopt plan", c.must("plan", "-out=adopt.tfplan"), "The apply only records cluster", uid)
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
			for _, args := range [][]string{{"apply", "adopt.tfplan"}, {"apply", "-auto-approve"}} {
				mustSay(t, strings.Join(args, " "), c.must(args...), "Nothing shows that cluster", "create token does not exactly match")
				assertClusterInstance(t, c, "", "", false)
			}
			c.addEnv("TF_VAR_adopt_only", "false")
			c.must("destroy", "-auto-approve")
			requireNoManagedState(t, c)
			unchanged("changed candidate")
			creates(0)
			if got := fakeUID(t, path); got != after {
				t.Fatalf("candidate UID changed from %s to %s", after, got)
			}

			// With the cluster's own token the same teardown deletes it.
			c.addEnv("TF_VAR_create_token", "different-after-plan")
			c.addEnv("TF_VAR_adopt_only", "true")
			c.must("apply", "-auto-approve")
			assertClusterInstance(t, c, after, "active", false)
			c.must("destroy", "-auto-approve")
			awaitFakeGone(t, path)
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
	config = strings.NewReplacer(clusterTypeV2, versionOne, `"acceptance"`, `"ignored rename"`,
		"node_count = 2", "node_count = 1", "storage_ceiling_gib = 100", "storage_ceiling_gib = var.adopt_only ? 50 : 100").Replace(config)
	writeFile(t, filepath.Join(c.dir, "main.tf"), config)
	c.addEnv("TF_VAR_adopt_only", "true")
	unchanged := clusterWrites(t, path)
	out := c.must("plan", "-out=adopt.tfplan")
	mustSay(t, "adopt plan", out, "Adopt-only doesn't send `cluster_type`", "Adopt-only doesn't send `display_name`",
		"Adopt-only doesn't send `node_pool`", "Adopt-only doesn't send `storage_ceiling_gib`")
	c.must("apply", "adopt.tfplan")
	shown := c.must("show")
	mustSay(t, "adopted state", shown, clusterTypeV2)
	mustNotSay(t, "adopted state", shown, versionOne, "ignored rename")
	assertClusterInstance(t, c, uid, "active", false)
	unchanged("adopt plan and apply")
	c.addEnv("TF_VAR_adopt_only", "false")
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
