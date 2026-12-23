package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccLifecycle_DestroyTimeoutResumesForWaitingResources(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	const shortDeleteTimeout = "3s"
	const shortDelete = `delete = "` + shortDeleteTimeout + `"`
	const retryDelete = `delete = "2m"`
	const subnetParent = "acc-resume-delete-subnet-network"
	const peeringOwner = "acc-resume-delete-peering-cluster"
	path := func(build func(map[string]string) string, name string) string {
		return build(map[string]string{
			"region": accRegion, "project": accProject, "id": name,
			"network": subnetParent, "vpc": "vpc-" + peeringOwner,
		})
	}
	cases := []struct{ kind, path, config string }{
		{instanceGroupType, path(instanceGroupPath, "acc-resume-delete-group"),
			slowObject(instanceGroupType, "acc-resume-delete-group", "acceptance", shortDelete)},
		{networkType, path(networkPath, "acc-resume-delete-network"),
			evpnConfig("acc-resume-delete-network", "acceptance")},
		{subnetType, path(subnetPath, "acc-resume-delete-subnet"),
			subnetConfig(subnetParent, "acc-resume-delete-subnet")},
		{securityGroupType, path(securityGroupPath, "acc-resume-delete-security"),
			securityGroupConfig("acc-resume-delete-security", false)},
		{peeringType, path(peeringPath, "acc-resume-delete-peering"),
			peeringConfig(peeringOwner, "acc-resume-delete-peering", vpcAPIPath("other", "vpc-inference"))},
		{fileStoreType, path(fileStorePath, "acc-resume-delete-store"),
			fileStoreConfig("acc-resume-delete-store", "acceptance", 1024, "{}")},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			if tc.kind != instanceGroupType {
				tc.config = strings.TrimSuffix(strings.TrimSpace(tc.config), "}") + "  timeouts { " + shortDelete + " }\n}\n"
			}
			addr := tc.kind + ".test"
			release := holdDeletingResponse(t, c, tc.path)
			c.write(tc.config)
			destroyed := false
			t.Cleanup(func() {
				if destroyed {
					return
				}
				release(false)
				c.write(strings.Replace(tc.config, shortDelete, retryDelete, 1))
				c.must("destroy", "-auto-approve")
			})
			deletes := requestCounter{method: http.MethodDelete, path: tc.path}
			deletes.start(t)()
			c.must("apply", "-auto-approve")
			uid := c.heldUID(addr)
			if uid == "" {
				t.Fatal("create did not record an object UID")
			}

			out, code := c.runCode("destroy", "-target="+addr, "-auto-approve")
			if code != 1 {
				t.Fatalf("destroy with a %s timeout exited %d, want 1:\n%s", shortDeleteTimeout, code, out)
			}
			mustSay(t, "timed-out destroy", out, "deleting")
			if got := c.heldUID(addr); got != uid {
				t.Fatalf("timed-out destroy kept UID %q, want %q", got, uid)
			}
			if err := deletes.once()(nil); err != nil {
				t.Fatal(err)
			}

			// Terraform takes the delete budget from state, so save it with
			// an apply while the original delete is still in flight.
			c.write(strings.Replace(tc.config, shortDelete, retryDelete, 1))
			c.must("apply", "-auto-approve")
			mustSay(t, "saved retry state", c.must("state", "show", addr), `state = "deleting"`, retryDelete)
			release(true)
			mustSay(t, "retry destroy", c.must("destroy", "-auto-approve"), "Destroy complete!")
			destroyed = true
			requireNoManagedState(t, c)
			if err := deletes.once()(nil); err != nil {
				t.Fatal(err)
			}
			if status, body, err := readFakeStore(tc.path); err != nil || status != http.StatusNotFound {
				t.Errorf("retried object is still in the fake: %s: HTTP %d, %v\n%s", tc.path, status, err, body)
			}
		})
	}
}

// The fake normally finishes teardown in a few reads. Hold the first real
// deleting response, without advancing the fake, until the retry can poll it.
func holdDeletingResponse(t *testing.T, c *cliRun, path string) func(retry bool) {
	t.Helper()
	// Hold the deleting response through the retry's initial refresh,
	// identity checks, and first poll. Later reads let the fake reap the row.
	const heldRetryReads = 4
	var deleting atomic.Pointer[[]byte]
	var retry, cleanup atomic.Bool
	var retryReads atomic.Int32
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != path || resp.StatusCode != http.StatusOK {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var row struct{ State string }
		if err := json.Unmarshal(body, &row); err != nil {
			return fmt.Errorf("decode %s for destroy timeout: %w", path, err)
		}
		if row.State == "deleting" {
			deleting.CompareAndSwap(nil, &body)
		}
		return nil
	}, func(w http.ResponseWriter, r *http.Request) bool {
		body := deleting.Load()
		if body == nil || r.Method != http.MethodGet || r.URL.Path != path || cleanup.Load() {
			return false
		}
		if retry.Load() && retryReads.Add(1) > heldRetryReads {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(*body); err != nil {
			t.Errorf("write held deleting response for %s: %v", path, err)
		}
		return true
	})
	return func(resume bool) {
		if resume {
			retry.Store(true)
		} else {
			cleanup.Store(true)
		}
	}
}
