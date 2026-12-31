package provider

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// destination describes a condition that prevents adoption of the
// object under the new name.
type destination struct {
	kind, name string
	// config is more of the configuration, for both objects.
	config map[string]any
	shows  func(object map[string]any)
	// only is when the object can show it, or "" for each time.
	only string
}

const (
	// beforeThePlan is a plan that sees it.
	beforeThePlan = "before the plan"
	// sinceThePlan is a plan that saw an object that fits.
	sinceThePlan = "since the plan"
	// sinceABusyPlan is a plan that saw an object that hadn't settled.
	sinceABusyPlan = "since a plan that saw it busy"
)

func showing(fields map[string]any) func(map[string]any) {
	return func(o map[string]any) { maps.Copy(o, fields) }
}

func nodePool(size int) map[string]any {
	return map[string]any{"node_pool": map[string]any{"gpu-workers": map[string]any{"node_count": size}}}
}

// refusedDestinations lists the reasons each resource type can reject takeover
// even after the provider verifies ownership.
func refusedDestinations() []destination {
	oldPool := ownedRegionPath + "/networking/address-pools/another"
	groupPool := func(name string, held int) map[string]any {
		return map[string]any{"nodePools": []any{map[string]any{
			"nodePool": name, "desiredCount": held, "readyCount": held, "notReadyCount": 0,
		}}}
	}
	out := []destination{
		{kind: ownership.Cluster, name: "higher storage ceiling", config: map[string]any{"storage_ceiling_gib": 100},
			shows: showing(map[string]any{"storage": map[string]any{"ceilingGiB": 200}})},
		// A takeover may remove nodes only if the plan showed those removals.
		{kind: ownership.Cluster, name: "more nodes", config: nodePool(1), only: sinceThePlan,
			shows: showing(map[string]any{"nodePools": []any{map[string]any{"id": "gpu-workers", "nodeCount": 9}}, "nodeCount": 9})},
		{kind: ownership.Cluster, name: "a version without a way to the configured one",
			config: map[string]any{"cluster_type": ownedRegionPath + "/compute/cluster-types/gpu-training"},
			shows:  showing(map[string]any{"clusterType": nil})},
		{kind: ownership.InstanceGroup, name: "more hosts", shows: showing(groupPool("gpu-workers", 3))},
		{kind: ownership.InstanceGroup, name: "another pool", shows: showing(groupPool("other", 1))},
		// Apply lowers the size of a store it takes over only if the plan showed that.
		{kind: ownership.FileStore, name: "more capacity", only: sinceThePlan, shows: showing(map[string]any{"capacityGiB": 2048})},
		{kind: ownership.Network, name: "another MTU", config: map[string]any{"evpn": map[string]any{"service_type": "l3vpn", "mtu": 9000}},
			shows: showing(map[string]any{"mtu": 1500})},
		{kind: ownership.Network, name: "another fabric", shows: func(o map[string]any) {
			delete(o, "evpn")
			o["type"], o["infiniband"] = "infiniband", map[string]any{}
		}},
		{kind: ownership.Subnet, name: "another pool", shows: showing(map[string]any{"addressPool": oldPool})},
		{kind: ownership.Subnet, name: "a gateway", config: map[string]any{subnetGatewayInput: false},
			shows: showing(map[string]any{"gateway": "10.0.0.254"})},
		{kind: ownership.Subnet, name: "other excluded ranges", config: map[string]any{"exclude_ranges": []any{"10.0.0.0/28"}},
			shows: showing(map[string]any{"excludeRanges": []any{"10.0.0.16/28"}})},
		{kind: ownership.Subnet, name: "a name", config: map[string]any{nameDisplayName: "wanted"},
			shows: showing(map[string]any{"displayName": "another"})},
		{kind: ownership.Subnet, name: "a description", config: map[string]any{nameDescription: "wanted"},
			shows: showing(map[string]any{"description": "another"})},
		{kind: ownership.VPCPeering, name: "a description", shows: showing(map[string]any{"description": "another"})},
		{kind: ownership.VPCPeering, name: "other tags", config: map[string]any{"tags": map[string]any{"team": "a"}},
			shows: showing(map[string]any{"tags": map[string]any{"team": "b"}})},
		{kind: ownership.Project, name: "suspended", shows: showing(map[string]any{"status": "suspended"})},
	}
	for kind, fields := range anotherSetting() {
		out = append(out, destination{kind: kind, name: "another setting", shows: showing(fields)})
	}
	return out
}

// TestAReplacementKeepsItsObjectForADestinationThatDoesNotFit checks that the
// provider preserves the original object if takeover would fail, regardless of
// when the destination became unsuitable.
func TestAReplacementKeepsItsObjectForADestinationThatDoesNotFit(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, d := range refusedDestinations() {
		for i, when := range []string{beforeThePlan, sinceThePlan, sinceABusyPlan} {
			if d.only != "" && d.only != when || when == sinceABusyPlan && !kindNamed(t, d.kind).Settles {
				continue
			}
			t.Run(d.kind+"/"+d.name+"/"+when, func(t *testing.T) {
				t.Parallel()
				destinationWorld(t, d, when, 3*n+i, api).keepsItsObject()
			})
		}
	}
}

func TestSubnetReplacementKeepsOmittedDestinationSettings(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	d := destination{kind: ownership.Subnet, shows: showing(map[string]any{
		"displayName": "destination name", "description": "destination description", "gateway": "10.0.0.254",
	})}
	t.Run(beforeThePlan, func(t *testing.T) {
		w := destinationWorld(t, d, beforeThePlan, 0, api)
		done := w.run()
		got, want := w.ended(done), ownership.ReplacementEnd{Exit: ownership.Succeeds, Sent: "delete", Row: ownership.Bound, Own: ownership.Gone}
		if got != want {
			t.Fatalf("got %+v, want %+v\nplan %q\napply %q", got, want, done.planWarns, done.applyErrs)
		}
		containsAll(t, "the plan warning", strings.Join(done.planWarns, "\n"),
			"deletes the subnet", w.own.id, "takes over", w.next.id, "its UID is the one in `adopt_uid`")
		for field, want := range map[string]string{
			nameDisplayName: "destination name", nameDescription: "destination description", nameGateway: "10.0.0.254",
		} {
			if got := rowText(t, done.row, field); got != want {
				t.Errorf("%s in state is %q, want %q", field, got, want)
			}
		}
	})
	for i, when := range []string{sinceThePlan, sinceABusyPlan} {
		t.Run(when, func(t *testing.T) {
			destinationWorld(t, d, when, i+1, api).keepsItsObject()
		})
	}
}

// TestAReplacementKeepsItsObjectWhileTheDestinationIsBusy covers an object
// whose settings all fit. A change that still runs can end in a failure.
func TestAReplacementKeepsItsObjectWhileTheDestinationIsBusy(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, kind := range ownership.Kinds() {
		if !kind.Creates || !kind.Settles {
			continue
		}
		busy := destination{kind: kind.Name, shows: showing(map[string]any{"state": creatingState})}
		for i, when := range []string{beforeThePlan, sinceThePlan} {
			t.Run(kind.Name+"/"+when, func(t *testing.T) {
				t.Parallel()
				destinationWorld(t, busy, when, 2*n+i, api).keepsItsObject()
			})
		}
	}
}

func kindNamed(t *testing.T, name string) ownership.Kind {
	t.Helper()
	for _, kind := range ownership.Kinds() {
		if kind.Name == name {
			return kind
		}
	}
	t.Fatalf("no kind %q", name)
	return ownership.Kind{}
}

// destinationWorld is a replacement onto an object that `adopt_uid` names.
func destinationWorld(t *testing.T, d destination, when string, n int, api *fake.Transport) *renamedWorld {
	t.Helper()
	w := newRenamedWorldWith(t, ownership.Replacement{
		Kind: kindNamed(t, d.kind), Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, n, api, d.config)
	switch when {
	case beforeThePlan:
		w.p.showAs(w.next.uid, d.shows)
	case sinceABusyPlan:
		w.p.showAs(w.next.uid, showing(map[string]any{"state": creatingState}))
	}
	w.between = func() {
		w.p.showAsIs(w.next.uid)
		w.p.showAs(w.next.uid, d.shows)
	}
	return w
}

func (w *renamedWorld) keepsItsObject() {
	w.t.Helper()
	done := w.run()
	if len(done.planErrs) > 0 {
		w.t.Errorf("the plan failed, and so would a destroy: %q", done.planErrs)
	}
	got, want := w.ended(done), ownership.ReplacementEnd{Exit: ownership.ApplyFails, Row: ownership.Kept, Own: ownership.Untouched}
	if got != want {
		w.t.Errorf("got %+v, want %+v\nplan %q\napply %q", got, want, done.planWarns, done.applyErrs)
	}
}

// TestAReplacementOntoASettledDestination checks that the next plan compares
// the destination once it's ready and that apply succeeds.
func TestAReplacementOntoASettledDestination(t *testing.T) {
	t.Parallel()
	api, err := fake.New(fake.Options{TokenLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for n, kind := range ownership.Kinds() {
		if !kind.Creates || !kind.Settles {
			continue
		}
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			w := destinationWorld(t, destination{kind: kind.Name, shows: func(map[string]any) {}}, sinceABusyPlan, n, api)
			w.keepsItsObject()
			w.p.forget()
			done := w.run()
			got, want := w.ended(done), ownership.ReplacementEnd{Exit: ownership.Succeeds, Sent: "delete", Row: ownership.Bound, Own: ownership.Gone}
			if got != want {
				t.Errorf("the second apply: got %+v, want %+v: %q %q", got, want, done.planErrs, done.applyErrs)
			}
		})
	}
}

// showAsIs stops overriding read responses for the object.
func (p *ownedPlatform) showAsIs(uid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.shown, uid)
}

// TestAccOwnership_ATakeoverMayChangeTheDestination covers both orders on the
// CLI. The takeover grows the store, and with create_before_destroy the delete
// comes after that. It mustn't take the new size for somebody else's change.
func TestAccOwnership_ATakeoverMayChangeTheDestination(t *testing.T) {
	cli, api := onEachCLI(t)
	for n, order := range []ownership.Order{ownership.DeleteFirst, ownership.CreateFirst} {
		t.Run(string(order), func(t *testing.T) {
			t.Parallel()
			w := newRenamedWorld(t, ownership.Replacement{
				Kind: kindNamed(t, ownership.FileStore), Row: ownership.ReadyRow, Order: order, There: ownership.Ready,
				Proof: ownership.UIDProof, Command: ownership.Apply,
			}, n, api)
			w.cli = cli
			w.config[nameCapacityGiB] = 2048
			done := w.run()
			got := w.ended(done)
			want := ownership.ReplacementEnd{Exit: ownership.Succeeds, Sent: got.Sent, Row: ownership.Bound, Own: ownership.Gone}
			w.at = w.next.id
			if got != want || w.live()["capacityGiB"] != 2048.0 {
				t.Errorf("got %+v, want %+v, and the store has %v GiB: %q %q", got, want, w.live()["capacityGiB"], done.planErrs, done.applyErrs)
			}
		})
	}
}
