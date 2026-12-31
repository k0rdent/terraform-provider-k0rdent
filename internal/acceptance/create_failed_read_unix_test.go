//go:build unix

package acceptance

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// A read is denied after the platform accepted the create, during the wait
// or after it. Following the error's advice keeps the same object.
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
		answerDeniedRead(t, w)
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
	if before := c.cliInstance(tc.address); before.Status != "tainted" {
		t.Fatalf("instance = %+v, want it tainted", before)
	}
	uid := c.holds(tc.address, tc.api)
	requireKeepAdvice(t, out)
	c.must("untaint", tc.address)
	c.must("apply", "-auto-approve")
	if rows := c.rowsAt(tc.address); !slices.Equal(rows, []heldRow{{uid: uid}}) || c.holds(tc.address, tc.api) != uid {
		t.Errorf("state holds %+v after the advised steps, want the same object %s", rows, uid)
	}
}

func answerDeniedRead(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	if _, err := io.WriteString(w, `{"error":{"code":403,"reason":"PERMISSION_DENIED","message":"fixture: missing read permission"}}`); err != nil {
		t.Errorf("answering the read: %v", err)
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
	if !strings.Contains(flat, "marks it tainted") || !strings.Contains(flat, "terraform untaint '<address>'") {
		t.Errorf("the error doesn't say how to keep the object:\n%s", out)
	}
	if strings.Contains(flat, "Apply again later") {
		t.Errorf("the error recommends the apply that replaces the object:\n%s", out)
	}
}

// A read that fails after a takeover's write ends the apply without a row, so
// there's nothing to untaint. The next plain apply takes the same object over.
func TestAccCreate_FailedReadKeepsAClaimedObject(t *testing.T) {
	fakeOnly(t, "it changes the fake's answer to a read")
	t.Parallel()
	eachAdoptingKind(t, func(t *testing.T, k adoptingKind) {
		// Count the reads in a successful run. Then fail each read in a separate run
		// and verify that the run stops.
		reads := claimWithAFailedRead(t, k, 0)
		t.Logf("a takeover reads the object %d times after its write", reads)
		if reads < k.claimReads || reads > 10 {
			t.Errorf("the takeover read the object %d times after its write, want %d: while it waits, after it, and before the row is saved", reads, k.claimReads)
		}
		for failing := range reads {
			claimWithAFailedRead(t, k, failing+1)
		}
		for _, fault := range []string{"deleting", "failed", "another UID"} {
			t.Run(fault, func(t *testing.T) { lostClaimGetsNoKeepAdvice(t, k, fault) })
		}
	})
}

// claimWithAFailedRead fails a selected read after the platform responds to the
// takeover write. The failure must end adoption without saving a row. With 0,
// all reads succeed and adoption completes. The function returns the number of
// reads.
func claimWithAFailedRead(t *testing.T, k adoptingKind, failing int32) int32 {
	t.Helper()
	c := newCLIRun(t)
	id := fmt.Sprintf("acc-claim-read-%s-%d", k.name, failing)
	object, address := k.collection+"/"+id, k.resource+".a"
	var claiming, patched atomic.Bool
	var reads, failed atomic.Int32
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		if claiming.Load() && resp.Request.Method == http.MethodPatch && resp.Request.URL.Path == object && resp.StatusCode/100 == 2 {
			patched.Store(true)
		}
		return nil
	}, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != object || !claiming.Load() || r.Method != http.MethodGet || !patched.Load() || reads.Add(1) != failing {
			return false
		}
		answerServerError(t, w)
		failed.Add(1)
		return true
	})
	c.destroyOnCleanup() // It runs before the proxy closes.
	writeAliased(c, k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	uid := c.holds(address, object)
	c.must("state", "rm", address)
	writeAliased(c, k.block("a", id, claimEditedTags)) // A takeover writes only what differs.
	claiming.Store(true)
	out, code := c.runCode("apply", "-auto-approve")
	claiming.Store(false)
	faults := min(failing, 1)
	if !patched.Load() || failed.Load() != faults || code != int(faults) {
		t.Fatalf("the takeover exited %d after a write (%t) and %d reads, %d of them failed, want %d for read %d:\n%s",
			code, patched.Load(), reads.Load(), failed.Load(), faults, failing, out)
	}
	if faults == 0 {
		tookOver(t, c, k, id, uid)
		return reads.Load()
	}
	if rows := c.rowsAt(address); len(rows) != 0 || strings.Contains(out, "terraform untaint") {
		t.Errorf("read %d: the stopped takeover left rows %+v:\n%s", failing, rows, out)
	}
	takesOverAgain(t, c, k, id, uid)
	return reads.Load()
}

// tookOver checks that the takeover has its row, untainted, for the object that
// was there, and that it made the edit.
func tookOver(t *testing.T, c *cliRun, k adoptingKind, id, uid string) {
	t.Helper()
	object, address := k.collection+"/"+id, k.resource+".a"
	if rows := c.rowsAt(address); !slices.Equal(rows, []heldRow{{uid: uid}}) || c.holds(address, object) != uid {
		t.Errorf("state holds %+v after the takeover, want the same object %s", rows, uid)
	}
	if tags, found := platformRow(t, object)["tags"].(map[string]any); !found || tags["team"] != "edited" {
		t.Errorf("the takeover left the tags %v, want the edit", tags)
	}
	requireOneObject(t, c, k, id)
}

// takesOverAgain is the plain apply after a takeover that stopped. It takes the
// same object over, untainted.
func takesOverAgain(t *testing.T, c *cliRun, k adoptingKind, id, uid string) {
	t.Helper()
	c.must("apply", "-auto-approve")
	tookOver(t, c, k, id, uid)
}

// lostClaimGetsNoKeepAdvice checks that the provider doesn't recommend keeping
// an object when reads after the takeover write show it shouldn't enter state.
func lostClaimGetsNoKeepAdvice(t *testing.T, k adoptingKind, fault string) {
	c := newCLIRun(t)
	id := "acc-claim-lost-" + k.name + "-" + strings.ToLower(fault[:3])
	api := k.collection + "/" + id
	var claiming, patched atomic.Bool
	var forged atomic.Int32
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
		if err := editPipelineResponseBody(resp, func(row map[string]any) { loseObject(row, fault) }); err != nil {
			return err
		}
		forged.Add(1)
		return nil
	}, nil)
	c.destroyOnCleanup()
	writeAliased(c, k.block("a", id, ""))
	c.must("apply", "-auto-approve")
	uid := c.holds(k.resource+".a", api)
	c.must("state", "rm", k.resource+".a")
	writeAliased(c, k.block("a", id, claimEditedTags))
	claiming.Store(true)
	out, ok := c.run("apply", "-auto-approve")
	claiming.Store(false)
	if ok || !patched.Load() || forged.Load() == 0 {
		t.Fatalf("the claim passed, sent no write (%t) or never read %s (%d reads):\n%s", patched.Load(), fault, forged.Load(), out)
	}
	if strings.Contains(out, "terraform untaint") {
		t.Errorf("the error gives steps to keep an object that reads %s:\n%s", fault, out)
	}
	if rows := c.rowsAt(k.resource + ".a"); len(rows) != 0 {
		t.Errorf("the stopped takeover left rows %+v:\n%s", rows, out)
	}
	// The platform's own object never changed, so a plain apply takes it over.
	takesOverAgain(t, c, k, id, uid)
}

func loseObject(row map[string]any, fault string) {
	if fault == "another UID" {
		row["uid"] = "99999999-9999-4999-8999-999999999999"
		return
	}
	row["state"] = fault
}
