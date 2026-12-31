//go:build unix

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

// networkWithSubnet is a network and its subnet. A new id replaces both, and
// each new object is made before the old one is deleted.
func networkWithSubnet(id string) string {
	return fmt.Sprintf(`
resource %[1]q "n" {
  id            = %[3]q
  allow_replace = true
  evpn          = { service_type = "l3vpn", vlan_id = "auto" }
  lifecycle {
    create_before_destroy = true
  }
}

resource %[2]q "s" {
  id            = "%[3]s-subnet"
  network       = %[1]s.n.id
  address_pool  = "/v1/regions/%[4]s/networking/address-pools/%[5]s"
  prefix_length = 24
  allow_replace = true
  lifecycle {
    create_before_destroy = true
  }
}
`, networkType, subnetType, id, accRegion, accAddressPool)
}

// stopBeforeTheNewSubnet replaces the network and its subnet, and interrupts the
// apply between the two creates. State then holds both old objects as deposed,
// and Terraform deletes them side by side.
func stopBeforeTheNewSubnet(t *testing.T, c *cliRun, name string) (oldNetwork, config string) {
	t.Helper()
	oldNetwork = projectAPIPath("/networking/networks/" + name + "-1")
	next := projectAPIPath("/networking/networks/" + name + "-2/subnets")
	beside := taggedNetwork(name+"-beside", "one")
	var once sync.Once
	reached := make(chan struct{})
	armed := false
	proxyClusterRequests(t, c, nil, func(_ http.ResponseWriter, r *http.Request) bool {
		if !armed || !strings.HasPrefix(r.URL.Path, next) {
			return false
		}
		once.Do(func() { close(reached) })
		<-r.Context().Done()
		return true
	})
	c.write(networkWithSubnet(name+"-1") + beside)
	c.must("apply", "-auto-approve")

	config = networkWithSubnet(name+"-2") + beside
	c.write(config)
	c.must("plan", "-out=stopped.tfplan")
	armed = true
	stopped := c.command("apply", "-no-color", "stopped.tfplan")
	if err := stopped.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(time.Minute):
		t.Error("the apply never came to the new subnet")
	}
	if err := stopped.Process.Signal(os.Interrupt); err != nil {
		t.Error(err)
	}
	if err := stopped.Wait(); err == nil {
		t.Error("the interrupted apply exited 0")
	}
	armed = false
	for _, address := range []string{networkType + ".n", subnetType + ".s"} {
		deposed := 0
		for _, row := range c.rowsAt(address) {
			if row.deposed {
				deposed++
			}
		}
		if deposed != 1 {
			t.Fatalf("%s has %d deposed rows, want 1: %+v", address, deposed, c.rowsAt(address))
		}
	}
	return oldNetwork, config
}

// The delete of a network that comes before its subnet is gone waits for the
// subnet, if that one is on its way out.
func TestAccNetwork_DeleteWaitsForItsLeavingSubnet(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it interrupts the apply in front of the fake")
	for next, args := range map[string][]string{
		"apply":   {"apply", "-auto-approve"},
		"destroy": {"destroy", "-auto-approve"},
	} {
		t.Run(next, func(t *testing.T) {
			t.Parallel()
			name := "acc-leaving-" + next
			c := newCLIRun(t)
			old, _ := stopBeforeTheNewSubnet(t, c, name)
			beside := projectAPIPath("/networking/networks/" + name + "-beside")
			uid := fakeUID(t, beside)
			c.step("the run after the stop", 0, "", args...)
			if status, _, err := readFake(old); err != nil || status != http.StatusNotFound {
				t.Errorf("the old network answers %d %v, want 404", status, err)
			}
			if next == "destroy" {
				return
			}
			if got := fakeUID(t, beside); got != uid {
				t.Error("the network beside it was replaced")
			}
			c.step("the next plan", 0, "No changes", "plan", "-detailed-exitcode")
			c.step("destroy", 0, "", "destroy", "-auto-approve")
		})
	}
}

// A subnet that nobody deletes still refuses the network at once.
func TestAccNetwork_DeleteStopsAtASubnetThatStays(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it adds a subnet behind the provider's back")
	const name = "acc-staying"
	c := newCLIRun(t)
	old, _ := stopBeforeTheNewSubnet(t, c, name)
	stays := old + "/subnets/" + name + "-other"
	status, body := sendFake(t, http.MethodPost, old+"/subnets", fmt.Sprintf(
		`{"id":%q,"addressPool":"/v1/regions/%s/networking/address-pools/%s","prefixLength":24}`, name+"-other", accRegion, accAddressPool))
	if status >= 300 {
		t.Fatalf("the other subnet: %d %s", status, body)
	}
	awaitFakeState(t, stays, "active")
	uid := fakeUID(t, stays)
	deletes := countRequests(t, http.MethodDelete, old)
	c.step("destroy with a subnet that stays", 1, "the network still holds subnet", "destroy", "-auto-approve")
	deletes(1)
	if got := fakeUID(t, stays); got != uid {
		t.Error("the other subnet was replaced")
	}
	deleteFakeFixture(t, stays)
	awaitFakeGone(t, stays)
	c.step("destroy once it is gone", 0, "", "destroy", "-auto-approve")
}
