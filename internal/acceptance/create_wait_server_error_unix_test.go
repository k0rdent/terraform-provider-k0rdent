//go:build unix

package acceptance

import (
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
)

func TestAccCreate_WaitRetriesServerError(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it injects a server error into a create poll")
	for _, tc := range interruptedPostCases("poll-500") {
		if tc.name == "project" {
			continue // Project creates don't wait.
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			createThroughServerError(t, tc)
		})
	}
}

func createThroughServerError(t *testing.T, tc interruptedPostCase) {
	t.Helper()
	c := newCLIRun(t)
	t.Cleanup(func() { tc.cleanup(t) })
	var posted atomic.Bool
	var reads atomic.Int32
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPost, tc.collection, http.StatusCreated) {
			posted.Store(true)
		}
		return nil
	}, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet || req.URL.Path != tc.api || !posted.Load() || reads.Add(1) != 1 {
			return false
		}
		answerServerError(t, w)
		return true
	})
	if tc.parent != "" {
		c.write(tc.parent)
		c.must("apply", "-auto-approve")
	}
	c.write(tc.parent + tc.config)
	out, code := c.runCode("apply", "-auto-approve")
	if reads.Load() == 0 {
		t.Fatalf("the fixture did not inject the 500:\n%s", out)
	}
	uid := c.holds(tc.address, tc.api)
	if rows := c.rowsAt(tc.address); code != 0 || !slices.Equal(rows, []heldRow{{uid: uid}}) {
		t.Errorf("apply exited %d, state holds %+v, want untainted UID %s:\n%s", code, rows, uid, out)
	}
	out, code = c.runCode("plan", "-detailed-exitcode")
	if code != 0 {
		t.Errorf("plan after create exited %d, want no changes:\n%s", code, out)
	}
}

func TestAccCreate_VPCSecurityGroupsWaitRetriesServerError(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it injects a server error into a binding create poll")
	const cluster = "acc-bind-poll-500"
	c := newCLIRun(t)
	vpc := generatedProjectPath + accProject + "/networking/vpcs/vpc-" + cluster
	var accepted, failed atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPost, vpc, http.StatusAccepted) {
			accepted.Store(true)
		}
		return nil
	}, func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet || req.URL.Path != vpc || !accepted.Load() || !failed.CompareAndSwap(false, true) {
			return false
		}
		answerServerError(t, w)
		return true
	})
	c.destroyOnCleanup()
	c.write(vpcBindingConfig(cluster, "acc-bind-poll-500-group", true))
	c.must("apply", "-auto-approve", "-target="+clusterType+".test", "-target="+securityGroupType+".test")
	out, code := c.runCode("apply", "-auto-approve")
	if !failed.Load() {
		t.Fatalf("the fixture did not inject the binding poll's 500:\n%s", out)
	}
	if row := c.cliInstance(vpcBindingAddr); code != 0 || row.Status == "tainted" {
		t.Errorf("binding apply exited %d with status %q, want an untainted row:\n%s", code, row.Status, out)
	}
	out, code = c.runCode("plan", "-detailed-exitcode")
	if code != 0 {
		t.Errorf("plan after binding create exited %d, want no changes:\n%s", code, out)
	}
}
