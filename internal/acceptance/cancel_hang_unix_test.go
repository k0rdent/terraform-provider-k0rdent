//go:build unix

package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// stoppingPlatform forwards responses until starts matches one. It holds later
// responses and, if holdFirst is set, the matching response too.
type stoppingPlatform struct {
	starts    func(resp *http.Response, row map[string]any) bool
	edit      func(row map[string]any) // changes the reads that follow the first one
	holdFirst bool
	// slow holds the first answer until the cancelled run gives up on it, and
	// delays each later one by this much. Zero holds them all until release.
	slow time.Duration
	// waitFor sets the number of responses to hold before cancellation. A value of
	// 0 defaults to 1.
	waitFor int

	mu             sync.Mutex
	armed, stopped bool
	heldFirst      atomic.Bool // whether slow has held its first answer
	held           chan string
	release        chan struct{}
}

func (p *stoppingPlatform) proxy(t *testing.T, c *cliRun, path string) {
	t.Helper()
	p.held, p.release = make(chan string, 999), make(chan struct{})
	t.Cleanup(p.resume)
	proxyClusterRequests(t, c, func(resp *http.Response) error {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if !p.stops(resp, path, body) {
			return nil
		}
		p.held <- resp.Request.Method + " " + resp.Request.URL.Path
		p.hold(resp.Request.Context())
		if p.edit != nil && resp.Request.Method == http.MethodGet && resp.Request.URL.Path == path {
			return editPipelineResponseBody(resp, p.edit)
		}
		return nil
	}, nil)
}

func (p *stoppingPlatform) hold(request context.Context) {
	switch {
	case p.slow == 0:
		<-p.release
	// The first answer to get here is the one held. The provider's next read can
	// arrive before this proxy sees that the first was abandoned, so waiting for
	// that would hold the next read too.
	case p.heldFirst.CompareAndSwap(false, true):
		select {
		case <-request.Done():
		case <-p.release:
		}
	default:
		select {
		case <-request.Done():
		case <-time.After(p.slow):
		}
	}
}

func (p *stoppingPlatform) stops(resp *http.Response, path string, body []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.armed || p.stopped {
		return p.armed
	}
	var row map[string]any
	if !strings.HasPrefix(resp.Request.URL.Path, path) || json.Unmarshal(body, &row) != nil && resp.StatusCode != http.StatusAccepted {
		return false
	}
	p.stopped = p.starts(resp, row)
	return p.stopped && p.holdFirst
}

func (p *stoppingPlatform) arm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = true
}

// resume ends the outage, once.
func (p *stoppingPlatform) resume() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.armed {
		p.armed = false
		close(p.release)
	}
}

func aWrite(resp *http.Response, _ map[string]any) bool {
	return resp.Request.Method != http.MethodGet && resp.StatusCode/100 == 2
}

// aReadAfterAWrite starts the outage at the first read in state that follows a write.
func aReadAfterAWrite(state string) func(*http.Response, map[string]any) bool {
	wrote := false
	return func(resp *http.Response, row map[string]any) bool {
		if resp.Request.Method != http.MethodGet {
			wrote = wrote || resp.StatusCode/100 == 2
			return false
		}
		return wrote && row["state"] == state
	}
}

type cancelCase struct {
	name, path, before, after string
	starts                    func() func(*http.Response, map[string]any) bool
	never                     bool // the change fails on every apply
}

func cancelCases(tag string) []cancelCase {
	written := func() func(*http.Response, map[string]any) bool { return aWrite }
	reads := func(state string) func() func(*http.Response, map[string]any) bool {
		return func() func(*http.Response, map[string]any) bool { return aReadAfterAWrite(state) }
	}
	pools := func(name, marker, labels string) string {
		return poolMetadataConfig(name, marker, map[string]string{"cpu-workers": "node_count = 1, labels = { role = \"" + labels + "\" }"})
	}
	const fails = "fake-pool-metadata-fails"
	const unconfirmed = fails + " fake-pool-metadata-rollback-unconfirmed"
	id := func(kind string) string { return "stop-" + kind + "-" + tag }
	return []cancelCase{
		{name: "upgrade", path: clusterAPIPath(id("up")), before: inferenceConfig(id("up"), 2, 2), after: inferenceConfig(id("up"), 4, 2), starts: written},
		{name: "failed upgrade", path: clusterAPIPath(id("fu")), before: inferenceConfig(id("fu"), 2, 2), after: inferenceConfig(id("fu"), 5, 2), starts: reads("failed"), never: true},
		{name: "group change", path: clusterAPIPath(id("gr")), before: markedCluster(id("gr"), "[]", ""), after: markedCluster(id("gr"), onlyGroupA(), ""), starts: written},
		{name: "scale", path: clusterAPIPath(id("sc")), before: inferenceConfig(id("sc"), 2, 2), after: inferenceConfig(id("sc"), 2, 3), starts: written},
		{name: "kept labels", path: clusterAPIPath(id("kl")), before: pools(id("kl"), fails, "old"), after: pools(id("kl"), fails, "new"), starts: reads("active"), never: true},
		{name: "failed labels", path: clusterAPIPath(id("fl")), before: pools(id("fl"), unconfirmed, "old"), after: pools(id("fl"), unconfirmed, "new"), starts: reads("failed"), never: true},
		{name: "security group", path: projectAPIPath("/networking/security-groups/" + id("sg")),
			before: ruledGroupConfig(id("sg"), "22"), after: ruledGroupConfig(id("sg"), "443"), starts: written},
		{name: "security group create", path: projectAPIPath("/networking/security-groups"),
			before: "", after: ruledGroupConfig(id("sgc"), "22"), starts: written},
		{name: "network", path: projectAPIPath("/networking/networks/" + id("net")),
			before: taggedNetwork(id("net"), "one"), after: taggedNetwork(id("net"), "two"), starts: written},
		{name: "VPC binding", path: projectAPIPath("/networking/vpcs/"), before: vpcBindingConfig(id("vpc"), id("vpc")+"-sg", true),
			after: strings.Replace(vpcBindingConfig(id("vpc"), id("vpc")+"-sg", true), "security_groups = [", "security_groups = ["+securityGroupType+".more.id, ", 1) +
				fmt.Sprintf("\nresource %q \"more\" {\n  id = %q\n}\n", securityGroupType, id("vpc")+"-more"), starts: written},
		{name: "file store", path: projectAPIPath("/storage/file-stores/" + id("fs")),
			before: fileStoreConfig(id("fs"), "plain", 512, oneConsumer), after: fileStoreConfig(id("fs"), "plain", 1024, oneConsumer), starts: written},
		{name: "instance group", path: "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/instance-groups/" + id("ig"),
			before: markedInstanceGroupConfig(id("ig"), "plain", 1), after: markedInstanceGroupConfig(id("ig"), "plain", 2), starts: written},
	}
}

func taggedNetwork(id, tag string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id   = %q
  tags = { a = %q }
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
    mtu          = 9000
  }
}
`, networkType, id, tag)
}

// cancelWhileStopped applies tc and signals the run once the platform holds an
// answer. It returns how long the run took to end after that, and its output.
func cancelWhileStopped(t *testing.T, c *cliRun, p *stoppingPlatform, tc cancelCase, sig syscall.Signal, limit time.Duration) (time.Duration, string) {
	t.Helper()
	p.proxy(t, c, tc.path)
	if tc.before != "" {
		c.write(formatted(tc.before))
		c.must("apply", "-auto-approve")
	}
	c.write(formatted(tc.after))
	p.arm()
	run := interruptedPost{c: c}
	run.start(t)
	for range max(p.waitFor, 1) {
		select {
		case <-p.held:
		case out := <-run.done:
			t.Fatalf("the apply ended before the platform stopped answering:\n%s", out)
		case <-time.After(time.Minute):
			t.Fatal("the platform never stopped answering")
		}
	}
	began := time.Now()
	run.signal(sig)
	if !run.stopsWithin(limit) {
		t.Errorf("the apply still ran %s after it was cancelled", limit)
	}
	took := time.Since(began).Round(100 * time.Millisecond)
	if p.slow == 0 {
		p.resume()
	}
	out := <-run.done
	p.resume()
	return took, out
}

// TestAccCancel_DuringAnOutage cancels the pipeline while an operation is
// running and the platform has stopped responding. Apply must exit before the
// runner kills it so Terraform can save state. The next apply must finish the
// change.
func TestAccCancel_DuringAnOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hangs the platform")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, holdFirst := range []bool{true, false} {
			tag := fmt.Sprintf("%d-%t", int(sig), holdFirst)
			for _, tc := range cancelCases(tag) {
				t.Run(fmt.Sprintf("%s/%s/held=%t", tc.name, sig, holdFirst), func(t *testing.T) {
					t.Parallel()
					c := newCLIRun(t)
					p := &stoppingPlatform{starts: tc.starts(), holdFirst: holdFirst}
					took, _ := cancelWhileStopped(t, c, p, tc, sig, cancelLimit)
					t.Logf("stopped after %s", took)
					if !tc.never && tc.before != "" {
						c.step("apply again", 0, "", "apply", "-auto-approve")
						c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
					}
					c.run("destroy", "-auto-approve")
					c.must("destroy", "-auto-approve")
					if tc.before == "" { // The lost create may have left its group.
						group := tc.path + "/stop-sgc-" + tag
						if status, _, err := readFake(group); err == nil && status == http.StatusOK {
							untilState(t, group, "active")
							mustSend(t, http.MethodDelete, group, "")
							awaitFakeGone(t, group)
						}
					}
				})
			}
		}
	}
}

// cancelLimit includes the 5s wait for a create response.
const cancelLimit = 8 * time.Second

// The run is cancelled while its platform is slow but still answers. State
// records what the change did, as it would without the cancel.
func TestAccCancel_SlowPlatformIsRecorded(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it slows the platform down")
	const events = "The platform's runtime event log"
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		cases := map[string]cancelCase{}
		for _, tc := range cancelCases(fmt.Sprintf("slow-%d", int(sig))) {
			cases[tc.name] = tc
		}
		for _, want := range []struct {
			name, state, says string
			holdFirst         bool
			edit              func(map[string]any)
		}{
			{name: "upgrade", state: "updating", edit: func(row map[string]any) {
				updatingRow(row)
				setOperation(row, "status", "running")
			}},
			{name: "failed upgrade", state: "failed", says: events},
			{name: "failed labels", state: "failed", says: events},
			{name: "group change", state: "active", holdFirst: true},
		} {
			t.Run(fmt.Sprintf("%s/%s", want.name, sig), func(t *testing.T) {
				t.Parallel()
				tc := cases[want.name]
				c := newCLIRun(t)
				p := &stoppingPlatform{starts: tc.starts(), holdFirst: want.holdFirst, slow: 150 * time.Millisecond, edit: want.edit}
				took, out := cancelWhileStopped(t, c, p, tc, sig, cancelLimit)
				t.Logf("stopped after %s", took)
				if got := c.cliInstance(clusterType + ".test").Attributes.State; got != want.state {
					t.Errorf("state records a %s cluster, want %s:\n%s", got, want.state, out)
				}
				if !strings.Contains(out, want.says) {
					t.Errorf("the apply doesn't quote the event log:\n%s", out)
				}
				if _, recorded := c.privateState(clusterType + ".test")["groups_execution"]; recorded != (tc.name == "group change") {
					t.Errorf("state records an unfinished group change: %t", recorded)
				}
				if !tc.never {
					c.step("apply again", 0, "", "apply", "-auto-approve")
					c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				}
				c.run("destroy", "-auto-approve")
				c.must("destroy", "-auto-approve")
			})
		}
	}
}

// The update's own timeout ran out first, so the read that follows it is
// already under way when the pipeline is cancelled.
func TestAccCancel_AfterTheTimeout(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it hangs the platform")
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		for _, tc := range cancelCases(fmt.Sprintf("late-%d", int(sig))) {
			if tc.name != "upgrade" && tc.name != "group change" {
				continue
			}
			t.Run(fmt.Sprintf("%s/%s", tc.name, sig), func(t *testing.T) {
				t.Parallel()
				tc.after = strings.Replace(tc.after, "  cluster_type", "  timeouts {\n    update = \"3s\"\n  }\n  cluster_type", 1)
				c := newCLIRun(t)
				// Only a group change whose own answer is lost is read back.
				p := &stoppingPlatform{starts: tc.starts(), holdFirst: tc.name == "group change", waitFor: 2}
				took, _ := cancelWhileStopped(t, c, p, tc, sig, cancelLimit)
				t.Logf("stopped after %s", took)
				c.step("apply again", 0, "", "apply", "-auto-approve")
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
				c.must("destroy", "-auto-approve")
			})
		}
	}
}
