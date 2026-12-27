//go:build unix

package acceptance

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// One read answers 500 after the platform accepted the create, during the
// wait or after it. Following the error's advice keeps the same object.
func TestAccCreate_FailedReadKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it changes the fake's answer to a read")
	t.Parallel()
	for _, read := range []struct {
		name string
		skip int32
	}{{"first", 0}, {"later", 2}} {
		for _, tc := range interruptedPostCases("read-" + read.name) {
			if tc.name == "project" {
				continue // A project create doesn't wait.
			}
			t.Run(read.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				failedReadKeepsTheObject(t, tc, read.skip)
			})
		}
	}
}

func failedReadKeepsTheObject(t *testing.T, tc interruptedPostCase, skip int32) {
	c := newCLIRun(t)
	t.Cleanup(func() { tc.cleanup(t) })
	var armed, posted atomic.Bool
	var reads atomic.Int32
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if armed.Load() && r.Method == http.MethodPost && r.URL.Path == tc.collection {
			posted.Store(true)
		}
		if !posted.Load() || r.Method != http.MethodGet || r.URL.Path != tc.api || reads.Add(1) != skip+1 {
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
	armed.Store(true)
	out, ok := c.run("apply", "-auto-approve")
	if reads.Load() <= skip {
		t.Fatalf("the create ended after %d reads, before the failed one:\n%s", reads.Load(), out)
	}
	if ok {
		t.Fatalf("the create passed although a read failed:\n%s", out)
	}
	before := c.cliInstance(tc.address)
	if before.Status != "tainted" {
		t.Fatalf("instance = %+v, want it tainted", before)
	}
	requireKeepAdvice(t, out)
	c.must("untaint", tc.address)
	c.must("apply", "-auto-approve")
	if after := c.cliInstance(tc.address); after.Attributes.UID != before.Attributes.UID || after.Status == "tainted" {
		t.Errorf("instance = %+v after the advised steps, want the same object %s", after, before.Attributes.UID)
	}
}

func answerServerError(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	if _, err := io.WriteString(w, `{"error":{"code":500,"message":"fixture: internal error"}}`); err != nil {
		t.Errorf("answering the read: %v", err)
	}
}

func requireKeepAdvice(t *testing.T, out string) {
	t.Helper()
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if !strings.Contains(flat, "marks it tainted") || !strings.Contains(flat, "terraform untaint <address>") {
		t.Errorf("the error doesn't say how to keep the object:\n%s", out)
	}
	if strings.Contains(flat, "Apply again later") {
		t.Errorf("the error recommends the apply that replaces the object:\n%s", out)
	}
}

// A claim records the object after its receipt change was sent. A read that
// fails then taints the row, and the advised steps keep the object.
func TestAccCreate_FailedReadKeepsAClaimedObject(t *testing.T) {
	fakeOnly(t, "it changes the fake's answer to a read")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		tainted := 0
		for failing := int32(1); failing <= 4; failing++ {
			c := newCLIRun(t)
			id := fmt.Sprintf("acc-claim-read-%s-%d", k.name, failing)
			var claiming, patched atomic.Bool
			var reads atomic.Int32
			proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != k.collection+"/"+id || !claiming.Load() {
					return false
				}
				if r.Method == http.MethodPatch {
					patched.Store(true)
				}
				if r.Method != http.MethodGet || !patched.Load() || reads.Add(1) != failing {
					return false
				}
				answerServerError(t, w)
				return true
			})
			c.destroyOnCleanup() // It runs before the proxy closes.
			address := k.resource + ".a"
			writeAliased(c, k.block("a", id, ""))
			c.must("apply", "-auto-approve")
			before := c.cliInstance(address).Attributes.UID
			c.must("state", "rm", address)
			claiming.Store(true)
			out, ok := c.run("apply", "-auto-approve")
			claiming.Store(false)
			if ok || len(k.addresses(c)) == 0 || c.cliInstance(address).Status != "tainted" {
				continue // The claim finished, or it kept no row to replace.
			}
			tainted++
			requireKeepAdvice(t, out)
			c.must("untaint", address)
			c.must("apply", "-auto-approve")
			if after := c.cliInstance(address); after.Attributes.UID != before || after.Status == "tainted" {
				t.Errorf("read %d: instance = %+v after the advised steps, want the same object %s", failing, after, before)
			}
		}
		if tainted == 0 {
			t.Error("no failed read tainted a claimed object")
		}
		for _, fault := range []string{"deleting", "failed", "another UID"} {
			t.Run(fault, func(t *testing.T) { lostClaimGetsNoKeepAdvice(t, k, fault) })
		}
	})
}

// Reads after the receipt change show an object that isn't worth keeping.
func lostClaimGetsNoKeepAdvice(t *testing.T, k adoptingKind, fault string) {
	c := newCLIRun(t)
	id := "acc-claim-lost-" + k.name + "-" + strings.ToLower(fault[:3])
	api := k.collection + "/" + id
	var claiming, patched atomic.Bool
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if resp.Request.URL.Path != api || !claiming.Load() {
			return nil
		}
		if resp.Request.Method == http.MethodPatch && resp.StatusCode/100 == 2 {
			patched.Store(true)
			return nil
		}
		if !patched.Load() || !pipelineResponseIs(resp, http.MethodGet, api, http.StatusOK) {
			return nil
		}
		return editPipelineResponseBody(resp, func(row map[string]any) { loseObject(row, fault) })
	}, nil)
	c.destroyOnCleanup()
	writeAliased(c, k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	c.must("state", "rm", k.resource+".a")
	claiming.Store(true)
	out, ok := c.run("apply", "-auto-approve")
	claiming.Store(false)
	if ok || !patched.Load() {
		t.Fatalf("the claim passed, or sent no receipt change (%t):\n%s", patched.Load(), out)
	}
	if strings.Contains(out, "terraform untaint") {
		t.Errorf("the error gives steps to keep an object that reads %s:\n%s", fault, out)
	}
}

func loseObject(row map[string]any, fault string) {
	if fault == "another UID" {
		row["uid"] = "99999999-9999-4999-8999-999999999999"
		return
	}
	row["state"] = fault
}
