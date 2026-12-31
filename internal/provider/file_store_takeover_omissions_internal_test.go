package provider

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestFileStoreTakeoverLeavesConsumerSettingsIntact(t *testing.T) {
	t.Parallel()
	for _, field := range []string{"mount_path", "network.mac_address", "network.guid"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			w := start(t, ownership.FileStore, ownership.NoRow, ownership.Absent, ownership.DerivedProof)
			ref, grant := "10.0.0.4", map[string]any{"mount_path": "/mnt/work"}
			if field != "mount_path" {
				ref, grant = storeGrantWithSelector(w, field)
			}
			omitted := maps.Clone(grant)
			if field == "mount_path" {
				delete(omitted, field)
			} else {
				network, ok := grant[nameNetwork].(map[string]any)
				if !ok {
					t.Fatalf("the grant has no network: %v", grant)
				}
				configured := maps.Clone(network)
				delete(configured, strings.TrimPrefix(field, "network."))
				omitted[nameNetwork] = configured
			}
			consumers := func(value map[string]any) map[string]any {
				return map[string]any{nameConsumers: map[string]any{ref: value}}
			}
			w.losesState(consumers(grant), consumers(omitted))
			out := w.apply()
			if len(out.planErrs) != 0 || !strings.Contains(strings.Join(out.planWarns, "\n"), field) ||
				!strings.Contains(strings.Join(out.applyErrs, "\n"), field) || out.row != nil || w.sent() != "" {
				t.Fatalf("warnings %q, errors %q %q, row present %t, writes %q, patch %v",
					out.planWarns, out.planErrs, out.applyErrs, out.row != nil, w.sent(), w.p.patched)
			}
			w.set(consumers(grant))
			w.applies()
			w.holds(w.uid)
			if w.sent() != "" {
				t.Fatalf("retry sent %q", w.sent())
			}
		})
	}
}

func storeGrantWithSelector(w *ownedWorld, field string) (string, map[string]any) {
	w.t.Helper()
	const ref = "trainers"
	path := w.scope() + "/compute/instance-groups"
	w.p.must(http.MethodPost, path, map[string]any{
		"id": ref, "clusterType": ownedRegionPath + "/compute/cluster-types/gpu-training",
		"nodePools": []any{map[string]any{"nodePool": "gpu-workers", "size": 1}},
	})
	w.p.await(path+"/"+ref, settledState)
	kind, apiField := "ethernet", "macAddress"
	if field == "network.guid" {
		kind, apiField = "infiniband", "guid"
	}
	answer := w.p.must(http.MethodGet, w.scope()+"/compute/instances", nil)
	for _, rawInstance := range asList(answer["instances"]) {
		instance := asMap(rawInstance)
		for _, raw := range asList(instance["networkConfiguration"]) {
			network := asMap(raw)
			if network["type"] == kind && network[apiField] != nil {
				return ref, map[string]any{"type": "instanceGroup", "network": map[string]any{
					"type": kind, strings.TrimPrefix(field, "network."): network[apiField],
				}}
			}
		}
	}
	w.t.Fatalf("no instance has a %s selector: %v", kind, answer)
	return "", nil
}
