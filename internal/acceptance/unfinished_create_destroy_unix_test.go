//go:build unix

package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const createTeardownSummary = "The unfinished create is being torn down"

// heldTeardown answers every read of one object with its first `deleting`
// answer until release, and counts the writes to it.
type heldTeardown struct {
	t                *testing.T
	path, collection string
	// finishesUnseen reports an active object as creating until its delete,
	// for a create that finishes between the refresh and the delete.
	finishesUnseen bool
	deleting       chan struct{}

	mu       sync.Mutex
	body     []byte
	released bool
	held     int // Reads answered with body.
	writes   []string
}

func holdTeardown(t *testing.T, c *cliRun, tc interruptedPostCase) *heldTeardown {
	t.Helper()
	h := &heldTeardown{t: t, path: tc.api, collection: tc.collection, deleting: make(chan struct{})}
	if tc.name == "instance-group" {
		// Deleting a group that's still creating cancels the create, and the
		// group never reads deleting.
		h.finishesUnseen = true
		testwait.Retry(context.Background(), 20, 0, func(int) (bool, time.Duration) {
			_, body, err := readFake(tc.api)
			return err != nil || !strings.Contains(string(body), `"state":"creating"`), 0
		})
	}
	proxyClusterRequests(t, c, h.remember, h.answer)
	return h
}

func (h *heldTeardown) remember(resp *http.Response) error {
	if resp.Request.Method != http.MethodGet || resp.Request.URL.Path != h.path || resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var row map[string]any
	if err := json.Unmarshal(body, &row); err != nil {
		return fmt.Errorf("decode %s: %w", h.path, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case row["state"] == "deleting" && h.body == nil:
		h.body = body
		close(h.deleting)
	case row["state"] == "active" && h.finishesUnseen && len(h.writes) == 0:
		row["state"] = "creating"
		return rewriteResponse(resp, http.StatusOK, row)
	}
	return nil
}

func (h *heldTeardown) answer(w http.ResponseWriter, r *http.Request) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Method != http.MethodGet && (r.URL.Path == h.collection || strings.HasPrefix(r.URL.Path, h.path)) {
		h.writes = append(h.writes, r.Method+" "+r.URL.Path)
	}
	if h.body == nil || h.released || r.Method != http.MethodGet || r.URL.Path != h.path {
		return false
	}
	h.held++
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(h.body); err != nil {
		h.t.Errorf("write the held answer for %s: %v", h.path, err)
	}
	return true
}

func (h *heldTeardown) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.released = true
}

func (h *heldTeardown) heldReads() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

func (h *heldTeardown) sent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.writes...)
}

// destroyKeptCreate keeps an interrupted create, then stops its destroy after
// the platform accepted the delete.
func destroyKeptCreate(t *testing.T, tc interruptedPostCase, byTimeout bool) (*cliRun, *heldTeardown, string) {
	t.Helper()
	p := holdPost(t, tc)
	p.signal(syscall.SIGINT)
	p.stopsWithin(time.Second)
	close(p.gate.release)
	out := <-p.done
	c, uid := p.c, liveFakeUID(t, tc.api)
	if !slices.Contains(p.rows(t), tc.address) {
		t.Fatalf("the interrupted create left %s with no state row:\n%s", tc.api, out)
	}
	requireUntaintedUID(t, c, tc.address, uid)

	h := holdTeardown(t, c, tc)
	t.Cleanup(h.release)
	destroy := []string{"destroy", "-target=" + tc.address, "-auto-approve"}
	if byTimeout {
		c.write(fmt.Sprintf("provider %q {\n  operation_timeout = \"4s\"\n}\n", provider.ProviderTypeName) + tc.parent + tc.config)
		out, code := c.runCode(destroy...)
		if code != 1 {
			t.Fatalf("the timed-out destroy exited %d, want 1:\n%s", code, out)
		}
		mustSay(t, "timed-out destroy", out, "run `terraform destroy` again")
		c.write(tc.parent + tc.config)
	} else {
		cmd := c.command(append(destroy, "-no-color")...)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		waitFor(t, cmd, &out, h.deleting)
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err == nil {
			t.Fatalf("the interrupted destroy exited 0:\n%s", out.String())
		}
	}
	select {
	case <-h.deleting:
	default:
		t.Fatal("the first destroy never saw the object deleting")
	}
	requireUntaintedUID(t, c, tc.address, uid)
	return c, h, uid
}

// finishesTheDelete runs destroy while the platform still reports deletion in
// progress. Once destroy starts waiting, the test completes the pending
// deletion. Destroy must succeed without sending a second delete request.
//
// Terraform prints "Destroying..." before the provider starts reading. Keep the
// object available for two reads after that message so the test can detect a
// duplicate delete after the first read.
func (h *heldTeardown) finishesTheDelete(c *cliRun, args ...string) {
	h.t.Helper()
	before := h.sent()
	cmd := c.command(append([]string{"destroy", "-auto-approve", "-no-color"}, args...)...)
	out := &onText{text: "Destroying...", seen: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		h.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-out.seen:
	case err := <-done:
		h.t.Fatalf("the second destroy stopped before its delete: %v\n%s", err, out.buf.String())
	}
	reads := h.heldReads()
	if !testwait.Within(h.t.Context(), time.Minute, 5*time.Millisecond, func(context.Context) bool {
		return h.heldReads() >= reads+2 || len(done) != 0
	}) || h.heldReads() < reads+2 {
		h.t.Errorf("the second destroy read the object %d times while it was deleting, want 2", h.heldReads()-reads)
	}
	h.release()
	if err := <-done; err != nil {
		h.t.Fatalf("the second destroy: %v\n%s", err, out.buf.String())
	}
	if after := h.sent(); len(after) != len(before) {
		h.t.Errorf("the second destroy sent %v", after[len(before):])
	}
	if status, body, err := readFakeStore(h.path); err != nil || status != http.StatusNotFound {
		h.t.Errorf("the object is still there: HTTP %d, %v\n%s", status, err, body)
	}
}

// waitFor starts cmd and returns once ready closes.
func waitFor(t *testing.T, cmd *exec.Cmd, out *bytes.Buffer, ready <-chan struct{}) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-time.After(time.Minute):
		err := errors.Join(cmd.Process.Kill(), cmd.Wait())
		t.Fatalf("%v never got there: %v\n%s", cmd.Args, err, out.String())
	}
}

// onText closes seen once the text has been written through it.
type onText struct {
	buf  bytes.Buffer
	text string
	seen chan struct{}
	once sync.Once
}

func (o *onText) Write(p []byte) (int, error) {
	n, err := o.buf.Write(p)
	if strings.Contains(o.buf.String(), o.text) {
		o.once.Do(func() { close(o.seen) })
	}
	return n, err
}

// The normal plan inside a destroy still sees the unfinished create, so it has
// to let the destroy reach the delete that's already under way.
func TestAccLifecycle_DestroyResumesAfterAnUnfinishedCreate(t *testing.T) {
	fakeOnly(t, "it holds the fake's answers to a create and a delete")
	t.Parallel()
	for name, byTimeout := range map[string]bool{"interrupt": false, "timeout": true} {
		for _, tc := range interruptedPostCases("again-" + name) {
			if tc.name == "project" {
				continue // Its create doesn't wait.
			}
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				c, h, _ := destroyKeptCreate(t, tc, byTimeout)
				h.finishesTheDelete(c, "-target="+tc.address)
				c.must("destroy", "-auto-approve")
				requireNoManagedState(t, c)
			})
		}
	}
}

// TestAccLifecycle_ApplyRefusesAnUnfinishedCreateBeingDeleted checks that apply
// reports a pending deletion without writing, even if the configuration
// changed. Only `adopt_only` can still be recorded because it requires no
// write.
func TestAccLifecycle_ApplyRefusesAnUnfinishedCreateBeingDeleted(t *testing.T) {
	fakeOnly(t, "it holds the fake's answers to a create and a delete")
	t.Parallel()
	const describe = "  description = \"edited\"\n"
	edits := map[string][]string{
		"network": {describe}, "security-group": {describe}, "file-store": {describe}, "instance-group": {describe},
		"cluster": {describe, "  on_destroy_busy = \"wait\"\n"},
	}
	for _, tc := range interruptedPostCases("refuse") {
		if tc.name == "project" {
			continue // Its create doesn't wait.
		}
		if tc.name == "cluster" {
			tc.config = withLines(tc.config, fmt.Sprintf("  create_token = %q\n", outcomeToken))
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, h, uid := destroyKeptCreate(t, tc, false)
			before := h.sent()

			out, code := c.runCode("plan", "-refresh-only", "-detailed-exitcode")
			if code != 2 {
				t.Errorf("the refresh-only plan exited %d, want 2 for the new state:\n%s", code, out)
			}
			mustSay(t, "refresh-only plan", out, createTeardownSummary)
			// Without a refresh the row still reads creating, so the apply resumes
			// the create and learns of the delete from its own read. The next
			// apply still refuses.
			out, code = c.runCode("apply", "-auto-approve", "-refresh=false")
			if code != 1 {
				t.Errorf("the apply without a refresh exited %d, want 1:\n%s", code, out)
			}
			out, code = c.runCode("apply", "-auto-approve")
			if code != 1 {
				t.Errorf("the next apply exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "next apply", out, "Error: "+createTeardownSummary)

			for _, lines := range append([]string{""}, edits[tc.name]...) {
				c.write(tc.parent + withLines(tc.config, lines))
				out, code := c.runCode("plan", "-detailed-exitcode")
				if code != 2 {
					t.Errorf("the plan with %q exited %d, want 2:\n%s", lines, code, out)
				}
				mustSay(t, "plan", out, createTeardownSummary, "run `terraform destroy`")
				out, code = c.runCode("apply", "-auto-approve")
				if code != 1 {
					t.Errorf("the apply with %q exited %d, want 1:\n%s", lines, code, out)
				}
				mustSay(t, "apply", out, "Error: "+createTeardownSummary, "Nothing was written", "run `terraform destroy`")
				requireUntaintedUID(t, c, tc.address, uid)
			}
			if tc.name == "cluster" {
				recordsTheTeardown(t, c, tc, uid)
			} else {
				c.write(tc.parent + tc.config)
			}
			if after := h.sent(); len(after) != len(before) {
				t.Errorf("the applies sent %v", after[len(before):])
			}
			h.finishesTheDelete(c)
			requireNoManagedState(t, c)
		})
	}
}

// recordsTheTeardown applies `adopt_only` to a cluster already being deleted,
// as a cleanup job does before destroy. The apply must succeed, retain the row,
// and report the pending deletion. The configuration stays in place for
// destroy.
func recordsTheTeardown(t *testing.T, c *cliRun, tc interruptedPostCase, uid string) {
	t.Helper()
	c.write(tc.parent + withLines(tc.config, "  adopt_only = true\n  on_create_timeout = \"keep\"\n"))
	out, code := c.runCode("plan", "-detailed-exitcode")
	if code != 2 {
		t.Errorf("the adopt-only plan exited %d, want 2:\n%s", code, out)
	}
	mustSay(t, "adopt-only plan", out, createTeardownSummary, "run `terraform destroy`")
	out, code = c.runCode("apply", "-auto-approve")
	if code != 0 {
		t.Errorf("the adopt-only apply exited %d, want 0:\n%s", code, out)
	}
	mustSay(t, "adopt-only apply", out, "Warning: "+createTeardownSummary, "The platform reports `deleting`",
		"run `terraform destroy`", "0 added, 1 changed, 0 destroyed")
	mustNotSay(t, "adopt-only apply", out, "An apply fails")
	requireUntaintedUID(t, c, tc.address, uid)
}

// withLines adds lines to the end of the configuration's last block.
func withLines(config, lines string) string {
	return formatHCL(strings.TrimSuffix(strings.TrimSpace(config), "}") + lines + "}\n")
}
