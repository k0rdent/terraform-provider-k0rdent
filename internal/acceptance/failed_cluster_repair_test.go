package acceptance

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// TestAccCreateToken_OnAFailedCluster checks that apply waits for recovery
// before writing a new token. If the cluster stays failed, the provider reports
// the platform's reason.
func TestAccCreateToken_OnAFailedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	const line = "  create_token = \"failed-cluster-token\"\n"
	for _, tc := range []struct {
		name, markers string
		comesBack     bool
	}{{"stays", createFails, false}, {"returns", watchdogFails, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "failed-token-" + tc.name
			c := newCLIRun(t)
			failedWithoutProof(t, c, name, tc.markers)
			c.write(importedFailed(name, tc.markers, line))
			t.Cleanup(func() { removeFromFake(t, name) })
			c.must("import", clusterType+".test", name)
			if tc.comesBack {
				c.step("the apply", 0, "1 changed", "apply", "-auto-approve")
				if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != "failed-cluster-token" {
					t.Errorf("the cluster holds token %q", got)
				}
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				return
			}
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || strings.Contains(out, "has not settled") {
				t.Errorf("the apply exited %d and says the cluster has not settled:\n%s", code, out)
			}
			mustSay(t, "the apply", out, "The cluster is still failed", "RESERVATION_FAILED", replaceAdvice,
				"The cluster's create token wasn't changed yet")
			if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != "" {
				t.Errorf("the failed cluster holds token %q", got)
			}
		})
	}
}

// State from v0.1.0 doesn't record the cluster's create token. Without a
// refresh, the plan can't tell whether to write a new one, and says so.
func TestAccCreateToken_PlanOverV010StateWithoutARefresh(t *testing.T) {
	t.Parallel()
	const name, token = "legacy-token", "legacy-token-new"
	const warns = "The plan doesn't check the cluster's create token"
	config := func(extra string) string {
		return strings.Replace(inferenceConfig(name, 1, 2), "  cluster_type", extra+"  cluster_type", 1)
	}
	c := newCLIRun(t)
	c.destroyOnCleanup()
	c.write(formatted(config("")))
	c.must("apply", "-auto-approve")
	forgetToken(t, c)
	if out := c.must("plan", "-refresh=false"); strings.Contains(out, warns) {
		t.Errorf("a configuration without a token warns:\n%s", out)
	}
	c.write(formatted(config("  create_token = \"" + token + "\"\n")))
	c.step("plan without a refresh", 0, warns, "plan", "-refresh=false")
	c.write(formatted(config("  allow_replace = true\n  create_token = \"" + token + "\"\n")))
	c.step("plan that replaces the cluster", 0, "doesn't write the configured token, unless it replaces the cluster",
		"plan", "-refresh=false", "-replace="+clusterType+".test")
	c.write(formatted(config("  create_token = \"" + token + "\"\n")))
	c.step("apply without a refresh", 0, warns, "apply", "-auto-approve", "-refresh=false")
	c.step("apply with a refresh", 0, "The cluster's create token tag will be written", "apply", "-auto-approve")
	if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != token {
		t.Errorf("the cluster holds token %q", got)
	}
	if out := c.must("plan", "-refresh=false"); strings.Contains(out, warns) || !strings.Contains(out, "No changes") {
		t.Errorf("the plan after it isn't empty or still warns:\n%s", out)
	}
}

// TestAccCreateToken_AfterAFailedUpgrade checks the token after a failed
// upgrade and reverts the version as the error directs.
func TestAccCreateToken_AfterAFailedUpgrade(t *testing.T) {
	t.Parallel()
	fakeOnly(t, markerOnly)
	config := func(name, token string, version, workers int, extra string) string {
		lines := "  create_token = \"" + token + "\"\n" + extra + "  cluster_type"
		return formatted(strings.Replace(inferenceConfig(name, version, workers), "  cluster_type", lines, 1))
	}
	const keep, larger = "  on_failed = \"keep\"\n", "  storage_ceiling_gib = 200\n"
	for _, tc := range []struct {
		name, extra string
		workers     int
		written     bool
		says        string
	}{
		{"waits", "", 2, false, "The cluster is still failed"},
		{"renamed", "  display_name = \"renamed\"\n", 2, false, "as it is, set `on_failed = \"keep\"`."},
		{"scaled", "", 3, false, "set `on_failed = \"keep\"` and take the change to `node_pool` out of the configuration."},
		{"kept", keep, 2, true, ""},
		{"kept-renamed", keep + "  display_name = \"renamed\"\n", 2, true, ""},
		{"kept-scaled", keep, 3, false, "a failed cluster takes no change to `node_pool`. To change its `tags`, " +
			"`display_name`, `description` or `create_token` as it is, take the change to `node_pool` out of the configuration."},
		{"kept-scaled-renamed", keep + "  display_name = \"renamed\"\n", 3, false, "a failed cluster takes no change to `node_pool`."},
		{"kept-storage", keep + larger, 2, false, "a failed cluster takes no change to `storage_ceiling_gib`."},
		{"kept-scaled-storage", keep + larger, 3, false, "take the change to `node_pool` and `storage_ceiling_gib` out of the configuration."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "failed-up-token-" + tc.name
			c := newCLIRun(t)
			c.destroyOnCleanup()
			c.write(config(name, "first", 4, 2, ""))
			c.must("apply", "-auto-approve")
			c.write(config(name, "first", 5, 2, ""))
			c.step("the upgrade that fails", 1, "did not reconcile", "apply", "-auto-approve")
			c.write(config(name, "second", 4, tc.workers, tc.extra))
			out, code := c.runCode("apply", "-auto-approve")
			held := "first"
			if tc.written {
				held = "second"
			} else {
				mustSay(t, "the apply", out, tc.says, "did not reconcile", "run `terraform destroy`",
					"The cluster's create token wasn't changed yet")
				if strings.HasPrefix(tc.name, "kept") && strings.Contains(out, "set `on_failed") {
					t.Errorf("the apply asks for a setting the configuration has:\n%s", out)
				}
			}
			if (code == 0) != tc.written {
				t.Errorf("the apply exited %d:\n%s", code, out)
			}
			if got := fakeTags(t, clusterAPIPath(name))[createTokenKey]; got != held {
				t.Errorf("the cluster holds token %q, want %q", got, held)
			}
			if tc.written {
				return
			}
			// Follow the recovery steps in the error.
			c.write(config(name, "second", 4, 2, keep))
			c.step("the apply without the other changes", 0, "", "apply", "-auto-approve")
			requireToken(t, name, "second")
		})
	}
}

// forgetToken simulates a row written by v0.1.0. It stores the UID in private
// data and omits the token information.
func forgetToken(t *testing.T, c *cliRun) {
	t.Helper()
	private := base64.StdEncoding.EncodeToString(mustJSON(t, map[string][]byte{"uid": c.privateState(clusterType + ".test")["uid"]}))
	dropOwnershipAttributes(t, c, clusterType+".test")
	editStateInstance(t, c, clusterType+".test", func(instance map[string]json.RawMessage) {
		instance["private"] = mustJSON(t, private)
	})
}

func requireInferenceVersion(t *testing.T, name string, want int) {
	t.Helper()
	var row struct{ ClusterType string }
	readFakeJSON(t, clusterAPIPath(name), &row)
	if row.ClusterType != inferenceVersion(want) {
		t.Errorf("the cluster is on %s, want version %d", row.ClusterType, want)
	}
}
