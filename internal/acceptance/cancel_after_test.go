package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// What a user sees after the cancel action stops a scale or an upgrade that
// an apply had stopped waiting for, through the real CLI. After an upgrade,
// or a scale the platform can't confirm it stopped before it changed the
// cluster, the cluster is `failed`, and the platform admits neither a scale
// nor an upgrade from there. API v1.3.1 settles a scale it stopped before it
// changed the cluster `active` instead.

// scaleCancelUnconfirmed has the fake settle a cancelled scale `failed`, as
// API v1.3.1 does when it can't confirm the scale left the cluster unchanged.
const scaleCancelUnconfirmed = "fake-scale-cancel-unconfirmed"

func cancelledCluster(name, version, markers string, workers int) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "%s/versions/%s"
  display_name = %q
  node_pool = {
    "`+accWorkerPool+`" = { node_count = %d }
  }
  timeouts {
    update = "1s"
  }
}
`, clusterType, name, clusterTypeRef, version, markers, workers)
}

var clusterTypeV2ID = accClusterTypeV2ID

// cancelAfterTimeout applies config, which has to time out, then cancels what
// it left running with the action, and the cluster settles settled. Every
// text on the way says where a cancel leaves a cluster, and the action's says
// so before it cancels.
func cancelAfterTimeout(t *testing.T, c *cliRun, name, config, settled string) {
	t.Helper()
	c.write(config)
	out, ok := c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the apply passed while the operation never settles:\n%s", out)
	}
	mustSay(t, "the timed-out apply", out, "which the platform then settles `failed`, or, from API v1.3.1, "+
		"`active` with its old node counts after a scale stopped before any change. A partially joined "+
		"scale-up settles `active` at the size that joined, and the next plan reads the node counts the platform retained")
	mustSay(t, "the action", invokeByCLI(t, name), "Cancelled operation",
		"is "+settled+", with nothing in flight",
		"A cancelled create or upgrade leaves the cluster `failed`",
		"A scale also settles `failed` if the platform can't confirm an active outcome",
		"a scale stopped before any change leaves the cluster `active` with its old node counts",
		"A partially joined scale-up removes the nodes that hadn't joined and leaves the cluster `active` at the size that had",
		"The next plan reads the node counts the platform retained")
	checkFakeStateNow(t, name, settled)
}

// A scale API v1.3.1 stopped before it changed the cluster leaves it `active`
// with the old node count. The next plan asks for the scale again, and its
// apply runs it.
func TestAccCluster_AfterAScaleCancelledBeforeItChangedTheCluster(t *testing.T) {
	t.Parallel()
	// The cluster is cancelled with the action.
	skipUnderOpenTofu(t, openTofuHasNoActions)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cancelled-scale-unchanged"
	c := newCLIRun(t)
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	cancelAfterTimeout(t, c, name, cancelledCluster(name, clusterTypeV2ID, "acceptance "+neverSettles, 2), "active")

	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan after the cancel was refused:\n%s", out)
	}
	mustSay(t, "the plan", out, "node_count = 1 -> 2", "0 to add, 1 to change, 0 to destroy")
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 2))
	if out, ok = c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the scale after the cancel failed:\n%s", out)
	}
	mustSay(t, "the apply", out, "0 added, 1 changed, 0 destroyed")
	out, _ = c.run("plan")
	mustSay(t, "the plan after the scale", out, "No changes.")
}

// A cancelled scale the platform can't confirm left the cluster unchanged
// keeps the old node count and leaves the cluster `failed`. The next plan
// asks for the scale again, and its apply fails, since the platform refuses a
// scale of a `failed` cluster. Setting the count back plans clean.
func TestAccCluster_AfterACancelledScale(t *testing.T) {
	t.Parallel()
	// The cluster is cancelled with the action.
	skipUnderOpenTofu(t, openTofuHasNoActions)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cancelled-scale"
	c := newCLIRun(t)
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	stuck := "acceptance " + neverSettles + " " + scaleCancelUnconfirmed
	cancelAfterTimeout(t, c, name, cancelledCluster(name, clusterTypeV2ID, stuck, 2), "failed")

	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan after the cancel was refused:\n%s", out)
	}
	mustSay(t, "the plan", out, "node_count = 1 -> 2", "0 to add, 1 to change, 0 to destroy")
	var unchanged func(string)
	if !realAPI {
		unchanged = clusterWrites(t, clusterAPIPath(name))
	}
	out, ok = c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the scale of a failed cluster passed:\n%s", out)
	}
	mustSay(t, "the apply", out, "Could not scale the cluster", "the cluster has not settled")
	if unchanged != nil {
		unchanged("scale after cancellation")
	}

	c.write(cancelledCluster(name, clusterTypeV2ID, stuck, 1))
	out, _ = c.run("plan")
	mustSay(t, "the plan with the count set back", out, "No changes.")
}

// A cancelled upgrade leaves the cluster bound to the old version. A plan
// that names the new one warns, its apply is refused with nothing sent, and
// `terraform destroy`, which plans first, still removes the cluster. Naming
// the old version again plans no change.
func TestAccCluster_AfterACancelledUpgrade(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	// The cluster is cancelled with the action.
	skipUnderOpenTofu(t, openTofuHasNoActions)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cancelled-upgrade"
	held := "acceptance " + holdsUpgrade
	c := newCLIRun(t)
	c.write(cancelledCluster(name, clusterTypeV2ID, held, 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve", "-refresh=false"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	newVersion := cancelledCluster(name, clusterTypeV3, held, 1)
	cancelAfterTimeout(t, c, name, newVersion, "failed")

	refusal := []string{versionRefused, "does not retry an upgrade from `failed`",
		"set `cluster_type` to \"" + clusterTypeRef + "/versions/" + clusterTypeV2ID + "\""}
	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan naming the new version was refused:\n%s", out)
	}
	mustSay(t, "the plan", out, append(refusal, "Warning: "+versionRefused, "0 to add, 1 to change, 0 to destroy")...)
	sentNothing := clusterWrites(t, clusterAPIPath(name))
	out, ok = c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the apply naming the new version passed:\n%s", out)
	}
	mustSay(t, "the apply", out, append(refusal, "Error: "+versionRefused, "This apply sent nothing")...)
	sentNothing("the apply")
	checkFakeStateNow(t, name, "failed")

	c.write(cancelledCluster(name, clusterTypeV2ID, held, 1))
	out, _ = c.run("plan")
	mustSay(t, "the plan with the old version", out, "No changes.")

	c.write(newVersion)
	out, ok = c.run("destroy", "-auto-approve")
	if !ok {
		t.Fatalf("the destroy naming the new version failed:\n%s", out)
	}
	mustSay(t, "the destroy", out, "Destroy complete! Resources: 1 destroyed.")
	if err := checkGoneAt(clusterAPIPath(name))(nil); err != nil {
		t.Error(err)
	}
}

// metadataCluster is a cluster at one worker with tags, and a description
// unless it's empty. It has no `timeouts` block, so an apply waits as long as
// a default configuration does.
func metadataCluster(name, displayName, description, team string) string {
	if description != "" {
		description = fmt.Sprintf("\n  description  = %q", description)
	}
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "%s/versions/%s"
  display_name = %q%s
  tags         = { team = %q }
  node_pool = {
    "`+accWorkerPool+`" = { node_count = 1 }
  }
}
`, clusterType, name, clusterTypeRef, clusterTypeV2ID, displayName, description, team)
}

// checkFakeMetadata fails unless the fake holds what the apply sent.
func checkFakeMetadata(t *testing.T, name, displayName, description, team string) {
	t.Helper()
	status, body, err := readFake("/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters/" + name)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s from the fake: %d %v", name, status, err)
	}
	var got struct {
		DisplayName string            `json:"displayName"`
		Description string            `json:"description"`
		Tags        map[string]string `json:"tags"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.DisplayName != displayName || got.Description != description || got.Tags["team"] != team {
		t.Errorf("the fake holds display name %q, description %q, team %q, want %q, %q, %q",
			got.DisplayName, got.Description, got.Tags["team"], displayName, description, team)
	}
}

// Tags, the display name and the description can still change after a
// cancel. The platform leaves the cluster `failed` through each, so the apply
// doesn't wait for it to become `active`.
func TestAccCluster_MetadataChangeToACancelledCluster(t *testing.T) {
	t.Parallel()
	// The cluster is cancelled with the action.
	skipUnderOpenTofu(t, openTofuHasNoActions)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cancelled-metadata"
	stuck := "acceptance " + neverSettles + " " + scaleCancelUnconfirmed
	c := newCLIRun(t)
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	cancelAfterTimeout(t, c, name, cancelledCluster(name, clusterTypeV2ID, stuck, 2), "failed")

	for _, step := range []struct{ what, displayName, description, team string }{
		{"a tag change", stuck, "", "ml"},
		{"a display name change", stuck + " renamed", "", "ml"},
		{"a description change", stuck + " renamed", "after the cancel", "ml"},
	} {
		c.write(metadataCluster(name, step.displayName, step.description, step.team))
		start := time.Now()
		out, ok := c.run("apply", "-auto-approve")
		if !ok {
			t.Fatalf("%s to a failed cluster failed:\n%s", step.what, out)
		}
		if took := time.Since(start); took > 30*time.Second {
			t.Errorf("%s to a failed cluster took %s", step.what, took.Round(time.Second))
		}
		mustSay(t, step.what, out, "0 added, 1 changed, 0 destroyed")
		checkFakeMetadata(t, name, step.displayName, step.description, step.team)
		checkFakeStateNow(t, name, "failed")
		out, _ = c.run("plan")
		mustSay(t, "the plan after "+step.what, out, "No changes.")
	}

	out, ok := c.run("destroy", "-auto-approve")
	if !ok {
		t.Fatalf("the destroy of the failed cluster failed:\n%s", out)
	}
	mustSay(t, "the destroy", out, "1 destroyed")
}

// A tag change to an `active` cluster still reaches the platform and plans
// clean after.
func TestAccCluster_TagChangeToAnActiveCluster(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-active-metadata"
	c := newCLIRun(t)
	c.write(metadataCluster(name, "acceptance", "", "ml"))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	c.write(metadataCluster(name, "acceptance", "", "infra"))
	out, ok := c.run("apply", "-auto-approve")
	if !ok {
		t.Fatalf("the tag change failed:\n%s", out)
	}
	mustSay(t, "the tag change", out, "0 added, 1 changed, 0 destroyed")
	checkFakeMetadata(t, name, "acceptance", "", "infra")
	checkFakeStateNow(t, name, "active")
	out, _ = c.run("plan")
	mustSay(t, "the plan after the tag change", out, "No changes.")
}

// scaleExecution is the operation a cluster runs while it scales, "" until it
// reads `updating` with one running.
func scaleExecution(t *testing.T, name string) string {
	t.Helper()
	_, body, err := readFake(clusterAPIPath(name))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		State     string `json:"state"`
		Operation struct {
			ExecutionID string `json:"executionId"`
			Status      string `json:"status"`
		} `json:"operation"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatal(err)
	}
	if c.State == "updating" && c.Operation.Status == "running" {
		return c.Operation.ExecutionID
	}
	return ""
}

// Someone else cancels the scale an apply is waiting for, and API v1.3.1
// stops it before it changed the cluster, which settles `active` with the old
// count. The apply fails with the provider's own error saying so, state keeps
// the count the platform has, and the next plan asks for the scale again,
// which the next apply runs.
func TestAccCluster_ScaleCancelledFromOutsideTheApply(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const name = "acc-cancelled-from-outside"
	c := newCLIRun(t)
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 1))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("create:\n%s", out)
	}
	t.Cleanup(func() {
		if out, ok := c.run("destroy", "-auto-approve"); !ok {
			t.Errorf("cleanup destroy failed:\n%s", out)
		}
	})
	scale := strings.Replace(cancelledCluster(name, clusterTypeV2ID, "acceptance "+neverSettles, 2), `update = "1s"`, `update = "2m"`, 1)
	c.write(scale)
	apply := c.command("apply", "-auto-approve", "-no-color")
	var printed bytes.Buffer
	apply.Stdout, apply.Stderr = &printed, &printed
	if err := apply.Start(); err != nil {
		t.Fatal(err)
	}
	cancelled := testwait.Retry(t.Context(), 600, 0, func(_ int) (bool, time.Duration) {
		execution := scaleExecution(t, name)
		if execution == "" {
			return false, 50 * time.Millisecond
		}
		if err := postFake(clusterAPIPath(name)+"/cancel", fmt.Sprintf(`{"executionId":%q}`, execution)); err != nil {
			t.Fatal(err)
		}
		return true, 0
	})
	err := apply.Wait()
	out := printed.String()
	if !cancelled {
		t.Fatalf("the scale never started:\n%s", out)
	}
	if err == nil {
		t.Fatalf("the apply whose scale was cancelled passed:\n%s", out)
	}
	mustSay(t, "the apply", out, "The scale was cancelled", "with 1 node(s) in `gpu-workers` (requested 2)",
		"The next plan shows any remaining change.")
	if strings.Contains(out, "inconsistent result") {
		t.Errorf("the apply left Terraform to report an inconsistent result:\n%s", out)
	}
	checkFakeStateNow(t, name, "active")

	out, ok := c.run("plan")
	if !ok {
		t.Fatalf("the plan after the cancel was refused:\n%s", out)
	}
	mustSay(t, "the plan", out, "node_count = 1 -> 2", "0 to add, 1 to change, 0 to destroy")
	c.write(cancelledCluster(name, clusterTypeV2ID, "acceptance", 2))
	if out, ok = c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("the scale after the cancel failed:\n%s", out)
	}
	out, _ = c.run("plan")
	mustSay(t, "the plan after the scale", out, "No changes.")
}
