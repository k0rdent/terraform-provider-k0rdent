package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const networkCollectionPath = "/networking/networks"

// swapCase is a kind whose object another tool replaces while a destroy runs.
type swapCase struct {
	kind, address string
	collection    string
	config        func(name string) string
	body          func(name string) string
}

func swapCases() []swapCase {
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject
	return []swapCase{
		{kind: "cluster", address: clusterType + ".test", collection: clusterCollection,
			config: func(name string) string { return importedFailed(name, "acceptance", "") },
			body: func(name string) string {
				return fmt.Sprintf(`{"id":%q,"clusterType":%q,"displayName":"another tool's","nodePools":[{"id":%q,"nodeCount":2}]}`,
					name, clusterTypeRef, accWorkerPool)
			}},
		{kind: "network", address: networkAddr, collection: scope + networkCollectionPath,
			config: func(name string) string { return evpnConfig(name, "acceptance") },
			body: func(name string) string {
				return fmt.Sprintf(`{"id":%q,"displayName":"another tool's","type":"evpn","evpn":{"type":"l3vpn"},"vlan":{"id":"auto"}}`, name)
			}},
	}
}

func (c swapCase) seed(t *testing.T, name string) string {
	t.Helper()
	if err := postFake(c.collection, c.body(name)); err != nil {
		t.Errorf("another tool's create of %s: %v", name, err)
		return ""
	}
	path := c.collection + "/" + name
	awaitFakeState(t, path, "active")
	return fakeUID(t, path)
}

func (c swapCase) remove(t *testing.T, name string) {
	t.Helper()
	path := c.collection + "/" + name
	status, body, err := callFake(http.MethodDelete, path)
	if err != nil || (status >= 300 && status != http.StatusNotFound && status != http.StatusConflict) {
		t.Errorf("deleting %s outside Terraform: %d %s %v", name, status, body, err)
		return
	}
	awaitFakeGone(t, path)
}

// swapProxy sits between a destroy and the platform. Every token lasts a
// second and every read takes longer, so each request waits for a new token.
type swapProxy struct {
	mu   sync.Mutex
	path string
	// swap runs once: during the first token request after `reads` reads of the
	// object, or when the DELETE has arrived if atDelete is set.
	swap     func()
	reads    int
	atDelete bool

	armed, swapped bool
	seen, deletes  int
	log            []string
}

func (p *swapProxy) intercept(_ http.ResponseWriter, r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.armed {
		return false
	}
	token := strings.HasSuffix(r.URL.Path, "/auth/token")
	switch {
	case token:
		p.log = append(p.log, "token")
		if !p.atDelete && p.deletes == 0 && p.seen >= p.reads {
			p.replace()
		}
	case r.URL.Path == p.path:
		p.log = append(p.log, r.Method)
		if r.Method == http.MethodGet {
			p.seen++
			// The platform answers once the token has run out.
			select {
			case <-r.Context().Done():
				return true
			case <-time.After(1100 * time.Millisecond):
			}
		}
		if r.Method == http.MethodDelete {
			p.deletes++
			if p.atDelete {
				p.replace()
			}
		}
	}
	return false
}

func (p *swapProxy) replace() {
	if !p.swapped {
		p.swapped = true
		p.log = append(p.log, "swap")
		p.swap()
	}
}

func (p *swapProxy) arm(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = on
}

// run applies one object and saves the plan of its destroy.
func (c swapCase) run(t *testing.T, name string, p *swapProxy) (cli *cliRun, ours string, theirs *string) {
	t.Helper()
	theirs = new(string)
	p.path = c.collection + "/" + name
	p.swap = func() {
		c.remove(t, name)
		*theirs = c.seed(t, name)
	}
	cli = newCLIRun(t)
	proxyClusterRequests(t, cli, shortTokens, p.intercept)
	t.Cleanup(func() { c.remove(t, name) })
	cli.write(c.config(name))
	cli.must("apply", "-auto-approve")
	ours = cli.holds(c.address, p.path)
	cli.must("plan", "-destroy", "-out=destroy.tfplan")
	return cli, ours, theirs
}

// Another tool replaces the object under the same ID while a destroy waits for
// a token. Whichever token it is, the DELETE must not reach the new object.
func TestAccDestroy_LeavesAnObjectReplacedDuringATokenWait(t *testing.T) { //nolint:paralleltest // Replaces objects on the shared fake.
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for _, c := range swapCases() {
		t.Run(c.kind, func(t *testing.T) {
			second := "acc-swap-second-" + c.kind
			t.Cleanup(func() { c.remove(t, second) })
			secondUID := c.seed(t, second)
			stopped := 0
			for reads := 0; ; reads++ {
				name := fmt.Sprintf("acc-swap-%s-%d", c.kind, reads)
				p := &swapProxy{reads: reads}
				cli, ours, theirs := c.run(t, name, p)
				p.arm(true)
				out, ok := cli.run("apply", "destroy.tfplan")
				p.arm(false)
				t.Logf("replaced after %d reads: %v", reads, p.log)
				if !ok {
					t.Fatalf("the destroy failed:\n%s", out)
				}
				requireNoManagedState(t, cli)
				if !p.swapped {
					break
				}
				stopped++
				if p.deletes != 0 {
					t.Errorf("replaced after %d reads: the destroy sent %d deletes to the other %s", reads, p.deletes, c.kind)
				}
				if got := fakeUID(t, p.path); got != *theirs {
					t.Errorf("the other %s has uid %s, want %s", c.kind, got, *theirs)
				}
				mustSay(t, "the destroy", out, fmt.Sprintf("The %s %q is another %s now", c.kind, name, c.kind), ours, *theirs, "sent nothing to it")
				cli.must("destroy", "-auto-approve")
				if got := fakeUID(t, p.path); got != *theirs {
					t.Errorf("after a second destroy the other %s has uid %s, want %s", c.kind, got, *theirs)
				}
			}
			if stopped < 2 {
				t.Errorf("only %d replacements came before the DELETE", stopped)
			}
			if got := fakeUID(t, c.collection+"/"+second); got != secondUID {
				t.Errorf("the second %s has uid %s, want %s", c.kind, got, secondUID)
			}
		})
	}
}

// The platform deletes by ID, so an object replaced after the last check can't
// be saved. The destroy says so, and the command it names ends well.
func TestAccDestroy_SaysThatItsDeleteReachedAnotherObject(t *testing.T) { //nolint:paralleltest // Replaces objects on the shared fake.
	fakeOnly(t, countsServed)
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	for _, c := range swapCases() {
		t.Run(c.kind, func(t *testing.T) {
			second := "acc-swap-late-second-" + c.kind
			t.Cleanup(func() { c.remove(t, second) })
			secondUID := c.seed(t, second)
			name := "acc-swap-late-" + c.kind
			p := &swapProxy{atDelete: true}
			cli, ours, theirs := c.run(t, name, p)
			p.arm(true)
			out, ok := cli.run("apply", "destroy.tfplan")
			p.arm(false)
			t.Logf("requests: %v", p.log)
			if ok {
				t.Fatalf("the destroy passed:\n%s", out)
			}
			mustSay(t, "the destroy", out, fmt.Sprintf("The destroy may have deleted another %s under %q", c.kind, name), ours, *theirs,
				"that delete probably reached the other one. The resource stays in state.", "otherwise `terraform destroy`")
			p.arm(true)
			sent := p.deletes
			cli.must("destroy", "-auto-approve")
			p.arm(false)
			if p.deletes != sent {
				t.Errorf("the second destroy sent %d more deletes", p.deletes-sent)
			}
			requireNoManagedState(t, cli)
			if got := fakeUID(t, c.collection+"/"+second); got != secondUID {
				t.Errorf("the second %s has uid %s, want %s", c.kind, got, secondUID)
			}
		})
	}
}
