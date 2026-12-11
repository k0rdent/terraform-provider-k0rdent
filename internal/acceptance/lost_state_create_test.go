package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// lostStateCreate is an object an apply made, whose state row was then lost,
// and which the platform changed before the configuration planned it again.
// Without state the plan creates it. The configured create token finds it
// and adopts it, so a readback that differs from the plan would taint it, and
// the next plan would replace it.
type lostStateCreate struct {
	addr, api, collection string
	config, matching      string
	// patch is the platform-side change, as a PATCH body.
	patch string
	// says is what the refusal names: the platform value as HCL.
	says []string
	// creates is how many create requests the stale retry's apply sends: one
	// answered 409, or none when a configured token looks up first.
	creates int
}

func (lc lostStateCreate) writes(t *testing.T) func(step string, creates int) {
	t.Helper()
	collection := &requestCounter{method: http.MethodPost, path: lc.collection}
	writes := []*requestCounter{{method: http.MethodPatch, path: lc.api}, {method: http.MethodDelete, path: lc.api}}
	if strings.HasPrefix(lc.api, clusterCollection) {
		for _, op := range []string{"/scale", "/upgrade", "/cancel"} {
			writes = append(writes, &requestCounter{method: http.MethodPost, path: lc.api + op})
		}
	}
	for _, w := range append(writes, collection) {
		w.start(t)()
	}
	return func(step string, creates int) {
		t.Helper()
		for _, w := range writes {
			if n, err := fakeServed(w.method, w.path); err != nil || n != w.before {
				t.Errorf("%s sent %d %s %s: %v", step, n-w.before, w.method, w.path, err)
			}
		}
		if n, err := fakeServed(http.MethodPost, lc.collection); err != nil || n-collection.before != creates {
			t.Errorf("%s sent %d creates, want %d: %v", step, n-collection.before, creates, err)
		}
	}
}

// checkLostStateCreate makes the object, drops its row, changes it on the
// platform, and applies the unchanged configuration again with no state. The
// plan is a create, since it can't tell this from a tainted row's
// replacement. Its apply adopts the object by its create token and must
// refuse to record it, naming the platform's values, so no row is tainted
// and the next plan is a create again, not a replacement. The way out the
// refusal names must then adopt the same object with no write and no taint,
// and plan nothing after.
func checkLostStateCreate(t *testing.T, lc lostStateCreate) {
	t.Helper()
	made := newCLIRun(t)
	made.write(lc.config)
	made.must("apply", "-auto-approve")
	uid := fakeUID(t, lc.api)
	t.Cleanup(func() {
		if strings.HasPrefix(lc.api, clusterCollection) {
			cancelAndRemoveClusterFromFake(t, lc.api, uid)
		} else if status, body := sendFake(t, http.MethodDelete, lc.api, ""); status >= 300 && status != http.StatusNotFound {
			t.Logf("removing %s: HTTP %d %s", lc.api, status, body)
		}
	})
	made.must("state", "rm", lc.addr)
	if err := patchFake(lc.api, lc.patch); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, lc.api, "active")

	c := newCLIRun(t)
	c.write(lc.config)
	requireNoManagedState(t, c)
	unchanged := lc.writes(t)
	c.must("plan", "-out=retry.tfplan")
	out, code := c.runCode("apply", "retry.tfplan")
	if rows, _ := c.runCode("state", "list"); code == 0 || strings.Contains(rows, lc.addr) {
		// Record the original failure when run against an unfixed provider.
		row, _ := c.runCode("state", "show", lc.addr)
		next, nextCode := c.runCode("plan", "-detailed-exitcode")
		t.Fatalf("the stale retry's apply exited %d:\n%s\nstate list:\n%s\nstate show (platform uid %s):\n%s\nnext plan exited %d:\n%s",
			code, out, rows, uid, row, nextCode, next)
	}
	says := []string{"Configuration differs from the platform", "This apply found the", "So nothing was recorded",
		"Set that in the configuration and plan again"}
	mustSay(t, "stale retry apply", out, append(says, lc.says...)...)
	mustNotSay(t, "stale retry apply", out, "adopt_only", "inconsistent result")
	t.Logf("stale retry apply (exit %d):\n%s", code, out)
	requireNoManagedState(t, c)
	unchanged("the refused retry", lc.creates)
	if fakeUID(t, lc.api) != uid {
		t.Fatalf("the refused retry replaced UID %s", uid)
	}
	if next, nextCode := c.runCode("plan", "-detailed-exitcode"); nextCode != 2 || strings.Contains(next, "must be replaced") {
		t.Fatalf("the plan after the refused retry exited %d, want a create:\n%s", nextCode, next)
	}

	unchanged = lc.writes(t)
	c.write(lc.matching)
	c.must("plan", "-out=retry.tfplan")
	c.must("apply", "retry.tfplan")
	if row := c.cliInstance(lc.addr); row.Status == "tainted" || fakeUID(t, lc.api) != uid {
		t.Fatalf("adopted row = %+v, want it untainted, and the platform UID still %s", row, uid)
	}
	c.must("plan", "-detailed-exitcode")
	unchanged("the way out and its next plan", lc.creates)
	c.must("destroy", "-auto-approve")
	t.Logf("The stale retry recorded nothing. Its way out adopted UID %s with no write or taint, and the next plan was empty.", uid)
}

func TestAccLostStateCreate_ClusterCreateToken(t *testing.T) { //nolint:paralleltest // Counts writes to the shared fake.
	fakeOnly(t, "it changes a cluster on the fake outside Terraform")
	const name = "acc-lost-state-cluster-token"
	config := strings.Replace(clusterConfig(name, 2), `display_name = "acceptance"`,
		`display_name = "acceptance"
  create_token = "acc-lost-state-cluster-token"`, 1)
	checkLostStateCreate(t, lostStateCreate{
		addr: clusterAddr, api: clusterAPIPath(name), collection: clusterCollection,
		config:   config,
		matching: strings.Replace(config, `display_name = "acceptance"`, `display_name = "platform name"`, 1),
		patch:    `{"displayName":"platform name"}`,
		says:     []string{"The platform has `display_name = \"platform name\"`."},
		creates:  1,
	})
}

func TestAccLostStateCreate_NetworkCreateToken(t *testing.T) { //nolint:paralleltest // Counts writes to the shared fake.
	fakeOnly(t, "it changes a network on the fake outside Terraform")
	const name = "acc-lost-state-network-token"
	collection := fmt.Sprintf("/v1/regions/%s/projects/%s/networking/networks", accRegion, accProject)
	withToken := strings.Replace(evpnConfig(name, "acceptance"), "  display_name",
		"  create_token = \"acc-lost-state-network-token\"\n  display_name", 1)
	checkLostStateCreate(t, lostStateCreate{
		addr: networkAddr, api: collection + "/" + name, collection: collection,
		config:   withToken,
		matching: strings.Replace(withToken, `team = "ml"`, `"team" = "platform"`, 1),
		// A PATCH replaces the whole map, so it keeps the create token's tag.
		patch: fmt.Sprintf(`{"tags":{"team":"platform",%q:"acc-lost-state-network-token"}}`, createTokenKey),
		says:  []string{"The platform has `tags = { \"team\" = \"platform\" }`."},
	})
}
