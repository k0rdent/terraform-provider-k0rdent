package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// outageProxy answers for the platform from the first DELETE of path on, or from
// the first token request if only those fail, until lasts is over.
type outageProxy struct {
	path  string
	lasts time.Duration
	outageKind

	mu      sync.Mutex
	armed   bool
	began   time.Time
	deletes []time.Duration
	passed  int
	refused int
}

// outageKind says which requests fail, and how.
type outageKind struct {
	name string
	// deletesOnly lets reads and token requests pass.
	deletesOnly bool
	// signIns fails only the token requests. A token lasts a second then.
	signIns bool
	// takesFirst lets the first DELETE pass.
	takesFirst bool
	// status is the answer. Zero is 502 and 504 in turn.
	status int
}

func (p *outageProxy) intercept(w http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.armed {
		return false
	}
	isDelete := r.Method == http.MethodDelete && r.URL.Path == p.path
	signIn := strings.HasSuffix(r.URL.Path, "/auth/token")
	if p.began.IsZero() && (isDelete || p.signIns && signIn) {
		p.began = time.Now()
	}
	since := time.Since(p.began)
	if isDelete {
		p.deletes = append(p.deletes, since.Round(100*time.Millisecond))
	}
	if p.began.IsZero() || since >= p.lasts || isDelete && p.takesFirst && len(p.deletes) == 1 {
		if isDelete {
			p.passed++
		}
		return false
	}
	if p.deletesOnly && !isDelete || p.signIns && !signIn {
		if isDelete {
			p.passed++
		}
		return false
	}
	status := p.status
	if status == 0 {
		status = http.StatusBadGateway
		if len(p.deletes)%2 == 0 {
			status = http.StatusGatewayTimeout
		}
	}
	p.refused++
	w.WriteHeader(status)
	return true
}

// shortTokens makes the destroy sign in again during the outage.
func (p *outageProxy) shortTokens(resp *http.Response) error {
	if !p.signIns || resp.StatusCode != http.StatusOK || !strings.HasSuffix(resp.Request.URL.Path, "/auth/token") {
		return nil
	}
	defer resp.Body.Close()
	var token map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil {
		return err
	}
	token["expires_in"] = 1
	return rewriteResponse(resp, resp.StatusCode, token)
}

func (p *outageProxy) arm(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = on
}

// quiet reports whether the outage has lasted for long, with no DELETE in the
// last second.
func (p *outageProxy) quiet(long time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.deletes) == 0 {
		return false
	}
	since := time.Since(p.began)
	return since >= long && since-p.deletes[len(p.deletes)-1] >= time.Second
}

// awaitPause returns once the destroy waits between two deletes, later than one
// request's own retries last.
func (p *outageProxy) awaitPause(t *testing.T) {
	t.Helper()
	if !testwait.Retry(t.Context(), 2400, 0, func(int) (bool, time.Duration) {
		return p.quiet(40 * time.Second), 50 * time.Millisecond
	}) {
		t.Fatal("the destroy never paused in the outage")
	}
}

func (p *outageProxy) sent() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.deletes)
}

// startOutage applies one object behind p and seeds a second one that no step
// may touch. The check it returns looks at the second one.
func (c swapCase) startOutage(t *testing.T, name, config string, p *outageProxy) (*cliRun, func()) {
	t.Helper()
	second := name + "-other"
	t.Cleanup(func() { c.remove(t, second) })
	secondUID := c.seed(t, second)
	p.path = c.collection + "/" + name
	cli := newCLIRun(t)
	proxyClusterRequests(t, cli, p.shortTokens, p.intercept)
	t.Cleanup(func() { c.remove(t, name) })
	cli.write(config)
	cli.must("apply", "-auto-approve")
	return cli, func() {
		t.Helper()
		if got := fakeUID(t, c.collection+"/"+second); got != secondUID {
			t.Errorf("the other %s has UID %q now, want %q", c.kind, got, secondUID)
		}
	}
}

// The platform can't be reached for 90 seconds, longer than one request's own
// retries last. One destroy gets through it.
func TestAccDestroy_OutlastsAGatewayOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for i, c := range swapCases() {
		for j, down := range []outageKind{
			{name: "deletes", deletesOnly: true},
			{name: "every request"},
			{name: "every request, 503", status: http.StatusServiceUnavailable},
			{name: "after the delete was taken", takesFirst: true},
			{name: "sign-ins", signIns: true},
		} {
			t.Run(c.kind+"/"+down.name, func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("acc-outage-%d-%d", i, j)
				p := &outageProxy{lasts: 90 * time.Second, outageKind: down}
				cli, othersKept := c.startOutage(t, name, c.config(name), p)
				p.arm(true)
				// Without a refresh, the first token request is the destroy's own.
				out, ok := cli.run("destroy", "-auto-approve", fmt.Sprintf("-refresh=%t", !down.signIns))
				p.arm(false)
				t.Logf("deletes after %v, %d requests refused", p.deletes, p.refused)
				if !ok {
					t.Fatalf("the destroy failed:\n%s", out)
				}
				if p.refused == 0 {
					t.Error("the destroy met no outage")
				}
				if first := p.deletes[0]; down.signIns && first < p.lasts {
					t.Errorf("a delete went out after %s, in the outage", first)
				}
				if p.passed != 1 {
					t.Errorf("%d deletes reached the platform, want 1", p.passed)
				}
				requireNoManagedState(t, cli)
				awaitFakeGone(t, p.path)
				othersKept()
			})
		}
	}
}

// A webhook subscription's check before each delete lists the subscriptions, so
// an outage of every request hits that too.
func TestAccDestroy_WebhookOutlastsAGatewayOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			t.Parallel()
			const secret = "  secret_wo = sha256(\"acc-outage\")\n  secret_wo_version = 1\n"
			name := fmt.Sprintf("acc-outage-%t", replace)
			other := strings.Replace(webhookWithoutSecret(name+"-other", secret), `"test"`, `"other"`, 1)
			cli := newCLIRun(t)
			p := &outageProxy{lasts: 90 * time.Second}
			proxyClusterRequests(t, cli, nil, p.intercept)
			cli.write(webhookWithoutSecret(name, secret) + other + fmt.Sprintf(`
output "test" {
  value = %[1]s.test.id
}

output "other" {
  value = %[1]s.other.id
}
`, webhookType))
			cli.destroyOnCleanup()
			cli.must("apply", "-auto-approve")
			t.Cleanup(func() { p.arm(false) })
			id, kept := cli.must("output", "-raw", "test"), cli.must("output", "-raw", "other")
			p.path = webhooksPath + "/" + id
			args := []string{"destroy", "-auto-approve", "-target=" + webhookType + ".test"}
			if replace {
				args = []string{"apply", "-auto-approve", "-replace=" + webhookType + ".test"}
			}
			p.arm(true)
			out, ok := cli.run(args...)
			p.arm(false)
			t.Logf("deletes after %v", p.deletes)
			if !ok || p.passed != 1 {
				t.Fatalf("%d deletes reached the platform, want 1:\n%s", p.passed, out)
			}
			var listed struct {
				Subscriptions []struct{ ID string }
			}
			readFakeJSON(t, webhooksPath, &listed)
			found := map[string]bool{}
			for _, s := range listed.Subscriptions {
				found[s.ID] = true
			}
			if found[id] || !found[kept] {
				t.Errorf("the deleted subscription is listed: %t, the other one: %t", found[id], found[kept])
			}
		})
	}
}

// An outage longer than the delete timeout ends in an error that says what was
// sent and what to do. Doing it deletes the object.
// The client's own five resends take up to 31 seconds, so the timeout is longer:
// only the waits after them count the deletes.
func TestAccDestroy_ReportsAnOutagePastItsTimeout(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for i, c := range swapCases() {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-outage-timeout-%d", i)
			config := c.config(name)
			end := strings.LastIndex(config, "}")
			config = config[:end] + "  timeouts {\n    delete = \"45s\"\n  }\n" + config[end:]
			p := &outageProxy{lasts: time.Hour, outageKind: outageKind{deletesOnly: true}}
			cli, othersKept := c.startOutage(t, name, config, p)
			p.arm(true)
			out, ok := cli.run("destroy", "-auto-approve")
			p.arm(false)
			t.Logf("deletes after %v:\n%s", p.deletes, out)
			said := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
			for _, want := range []string{
				fmt.Sprintf("The delete was sent %d times, and the last answer was `50", len(p.deletes)),
				"The next run checks the " + c.kind + " first and goes on from there.",
				"otherwise `terraform destroy`",
			} {
				if ok || !strings.Contains(said, want) {
					t.Errorf("the destroy doesn't say %q", want)
				}
			}
			cli.must("destroy", "-auto-approve")
			requireNoManagedState(t, cli)
			awaitFakeGone(t, p.path)
			othersKept()
		})
	}
}

// Another tool replaces the object while the destroy pauses in an outage. The
// next try finds the other one and leaves it alone.
func TestAccDestroy_LeavesAnObjectReplacedDuringAnOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for i, c := range swapCases() {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-outage-swap-%d", i)
			p := &outageProxy{lasts: time.Hour, outageKind: outageKind{deletesOnly: true}}
			cli, othersKept := c.startOutage(t, name, c.config(name), p)
			ours := cli.holds(c.address, p.path)
			p.arm(true)
			run := startDestroy(t, cli)
			p.awaitPause(t)
			c.remove(t, name)
			theirs := c.seed(t, name)
			p.arm(false)
			before := p.sent()
			out, err := run.wait()
			if err != nil {
				t.Errorf("the destroy failed: %v", err)
			}
			mustSay(t, "the destroy", out, fmt.Sprintf("The %s %q is another %s now", c.kind, name, c.kind), ours, theirs)
			requireNoManagedState(t, cli)
			cli.must("destroy", "-auto-approve")
			if got := fakeUID(t, p.path); got != theirs {
				t.Errorf("the other %s has UID %q, want %q", c.kind, got, theirs)
			}
			if p.sent() != before {
				t.Errorf("%d more deletes went out", p.sent()-before)
			}
			othersKept()
		})
	}
}

// An interrupt ends the pause at once. The object stays in state, and the next
// destroy deletes it.
func TestAccDestroy_StopsAtOnceInAnOutagePause(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for i, c := range swapCases() {
		t.Run(c.kind, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-outage-stop-%d", i)
			p := &outageProxy{lasts: time.Hour, outageKind: outageKind{deletesOnly: true}}
			cli, othersKept := c.startOutage(t, name, c.config(name), p)
			uid := cli.holds(c.address, p.path)
			p.arm(true)
			run := startDestroy(t, cli)
			p.awaitPause(t)
			before, stopped := p.sent(), time.Now()
			if err := run.cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			out, err := run.wait()
			took := time.Since(stopped)
			p.arm(false)
			t.Logf("stopped after %s:\n%s", took, out)
			if err == nil || took > 3*time.Second || p.sent() != before {
				t.Errorf("ended after %s with %v and %d more deletes, want an error at once", took, err, p.sent()-before)
			}
			if got := cli.holds(c.address, p.path); got != uid {
				t.Errorf("state holds UID %q, want %q", got, uid)
			}
			cli.must("destroy", "-auto-approve")
			requireNoManagedState(t, cli)
			awaitFakeGone(t, p.path)
			othersKept()
		})
	}
}

// Many objects go at once, and none of them can be reached for 90 seconds. The
// destroy gets through, and doesn't flood a platform that has just come back.
func TestAccDestroy_ManyObjectsOutlastAnOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	const objects, lasts = 20, 90 * time.Second
	c := swapCases()[1]
	name := "acc-outage-many"
	config := strings.Replace(c.config(name), fmt.Sprintf("%q", name), fmt.Sprintf(`"%s-${count.index}"`, name), 1)
	start := strings.Index(config, `resource "k0rdent_network"`)
	start += strings.Index(config[start:], "{") + 1
	config = config[:start] + fmt.Sprintf("\n  count = %d\n", objects) + config[start:]

	var mu sync.Mutex
	var began time.Time
	armed, refused := false, 0
	perSecond := map[int]int{}
	cli := newCLIRun(t)
	proxyClusterRequests(t, cli, nil, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if armed && began.IsZero() && r.Method == http.MethodDelete {
			began = time.Now()
		}
		if began.IsZero() || time.Since(began) >= lasts {
			return false
		}
		refused++
		perSecond[int(time.Since(began)/time.Second)]++
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	for i := range objects {
		t.Cleanup(func() { c.remove(t, fmt.Sprintf("%s-%d", name, i)) })
	}
	cli.write(config)
	cli.must("apply", "-auto-approve")
	mu.Lock()
	armed = true
	mu.Unlock()
	started := time.Now()
	cli.must("destroy", "-auto-approve")
	mu.Lock()
	defer mu.Unlock()
	busiest := 0
	for _, n := range perSecond {
		busiest = max(busiest, n)
	}
	t.Logf("%d objects in %s: %d requests in the outage, at most %d in one second", objects, time.Since(started), refused, busiest)
	// Terraform destroys ten at a time. Each has one request on its way.
	if limit := 10 * int(lasts/time.Second); refused > limit {
		t.Errorf("%d requests in %s, want at most %d", refused, lasts, limit)
	}
	requireNoManagedState(t, cli)
	for i := range objects {
		awaitFakeGone(t, fmt.Sprintf("%s/%s-%d", c.collection, name, i))
	}
}

type startedDestroy struct {
	cmd  *exec.Cmd
	out  bytes.Buffer
	done chan error
}

func startDestroy(t *testing.T, cli *cliRun) *startedDestroy {
	t.Helper()
	d := &startedDestroy{cmd: cli.command("destroy", "-auto-approve"), done: make(chan error, 1)}
	d.cmd.Stdout, d.cmd.Stderr = &d.out, &d.out
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { d.done <- d.cmd.Wait() }()
	return d
}

func (d *startedDestroy) wait() (string, error) {
	err := <-d.done
	return d.out.String(), err
}
