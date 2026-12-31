//go:build unix

package acceptance

import (
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// documentedGrant returns the k0rdent_instances example up to its file store,
// with the store named id.
func documentedGrant(t *testing.T, id string) string {
	t.Helper()
	example, err := os.ReadFile("../../examples/data-sources/k0rdent_instances/data-source.tf")
	if err != nil {
		t.Fatal(err)
	}
	const cut = "# Only the group's running hosts."
	documented, _, found := strings.Cut(string(example), cut)
	if !found || !strings.Contains(documented, `= "datasets"`) {
		t.Fatalf("the example has no %q or no file store named datasets", cut)
	}
	return strings.Replace(documented, `= "datasets"`, `= "`+id+`"`, 1)
}

// unsortedGrant is the example as it was in 0.1, which took the first interface
// the data source listed.
func unsortedGrant(t *testing.T, documented string) string {
	t.Helper()
	old := strings.NewReplacer("sort(compact([", "[", "]))", "]").Replace(documented)
	if old == documented {
		t.Fatal("the example no longer sorts the interfaces")
	}
	return old
}

// interfacesBeside inserts the fixture interfaces before and after each host's
// existing interfaces in the response.
type interfacesBeside struct {
	before, after atomic.Pointer[[]any]
	listed        atomic.Int32
}

func ethernetNIC(mac string) any {
	nic := map[string]any{"type": "ethernet", "ipAddresses": []any{}}
	if mac != "" {
		nic["macAddress"] = mac
	}
	return nic
}

func (b *interfacesBeside) list(before, after []any) {
	b.before.Store(&before)
	b.after.Store(&after)
	b.listed.Store(0)
}

func (b *interfacesBeside) modify(resp *http.Response) error {
	if resp.Request.Method != http.MethodGet || !strings.HasSuffix(resp.Request.URL.Path, "/instances") {
		return nil
	}
	return editPipelineResponseBody(resp, func(page map[string]any) {
		hosts, ok := page["instances"].([]any)
		if !ok {
			return
		}
		for _, item := range hosts {
			host, isHost := item.(map[string]any)
			own, isList := host["networkConfiguration"].([]any)
			if !isHost || !isList {
				continue
			}
			host["networkConfiguration"] = slices.Concat(*b.before.Load(), own, *b.after.Load())
			b.listed.Add(1)
		}
	})
}

// The platform can list a host's network interfaces in another order. The
// documented expression keeps a file store grant on the same interface.
func TestAccInstances_InterfaceOrderKeepsTheGrant(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it lists the interfaces in another order in front of the fake")
	const (
		name = "acc-nic-order"
		// The fake's own addresses start with 02.
		lowest, highest = "00:00:5e:00:53:01", "fe:00:5e:00:53:01"
	)
	documented := documentedGrant(t, name)
	rest := strings.Replace(instanceGroupConfig(name+"-group", 1), `"test"`, `"trainers"`, 1) + taggedNetwork(name+"-beside", "one")
	sorted, unsorted := formatted(rest+documented), formatted(rest+unsortedGrant(t, documented))
	const unchanged = "No changes"
	plan := []string{"plan", "-detailed-exitcode"}

	c := newCLIRun(t)
	nics := &interfacesBeside{}
	high := []any{ethernetNIC(highest)}
	nics.list(nil, high)
	proxyClusterRequests(t, c, nics.modify, nil)

	// A grant made with the 0.1 example, on a host whose interfaces were
	// already in order, stays as it is.
	c.write(unsorted)
	c.must("apply", "-auto-approve")
	beside, store := projectAPIPath("/networking/networks/"+name+"-beside"), projectAPIPath("/storage/file-stores/"+name)
	besideUID, storeUID := fakeUID(t, beside), fakeUID(t, store)
	c.write(sorted)
	c.step("plan with the sorted example", 0, unchanged, plan...)

	nics.list(high, nil)
	c.step("plan with the interfaces in another order", 0, unchanged, plan...)
	c.step("apply", 0, "0 added, 0 changed, 0 destroyed", "apply", "-auto-approve")
	nics.list([]any{ethernetNIC("")}, high)
	c.step("plan with an interface without an address", 0, unchanged, plan...)
	if nics.listed.Load() == 0 {
		t.Fatal("no host was listed in another order")
	}

	// When a lower address appears, both examples plan an update to the grant.
	low := []any{ethernetNIC(lowest)}
	nics.list(nil, low)
	c.step("plan with the sorted example, lowest last", 2, "0 to add, 1 to change, 0 to destroy", plan...)
	c.step("the same plan names the new interface", 2, lowest, plan...)
	c.write(unsorted)
	c.step("plan with the 0.1 example, lowest last", 2, "0 to add, 1 to change, 0 to destroy", plan...)
	c.step("the 0.1 example names the new interface too", 2, lowest, plan...)

	if got := fakeUID(t, beside); got != besideUID {
		t.Errorf("the network beside it was replaced: %s, then %s", besideUID, got)
	}
	if got := fakeUID(t, store); got != storeUID {
		t.Errorf("the file store was replaced: %s, then %s", storeUID, got)
	}
	c.step("destroy", 0, "", "destroy", "-auto-approve")
	if status, _, err := readFake(store); err != nil || status != http.StatusNotFound {
		t.Errorf("after the destroy the file store answers %d %v, want 404", status, err)
	}
	if status, _, err := readFake(beside); err != nil || status != http.StatusNotFound {
		t.Errorf("after the destroy the network answers %d %v, want 404", status, err)
	}
}
