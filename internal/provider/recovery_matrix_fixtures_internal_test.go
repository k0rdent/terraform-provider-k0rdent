package provider

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const (
	recoveryWorker      = "gpu-workers"
	recoveryCount       = "node_pool." + recoveryWorker + ".node_count"
	recoveryGroupSize   = "node_pool." + recoveryWorker + ".size"
	recoveryLabel       = "node_pool." + recoveryWorker + ".labels"
	recoveryTaint       = "node_pool." + recoveryWorker + ".taints"
	recoveryFailedGroup = "fake-render-fails-once"
)

// The table varies settings that a takeover can write to the live object.
// SSH users and their public keys are fixed at compute creation.
// release_instances names already-deprovisioned hosts for a size change;
// it is a command input without a live setting to read back or omit.
func recoverySettings() map[string][]recoverySetting {
	groupList := recoveryList(nameSecurityGroups, "securityGroups", true,
		[]any{"guard", othersGroup}, []any{"guard"}, []any{"guard", "extra"}, []any{"guard", othersGroup, "extra"})
	tags := recoveryMap("tags", "tags", "team", "zone", "tier")
	out := map[string][]recoverySetting{
		ownership.Cluster: {
			recoveryNumber(recoveryCount, "nodePools.id=gpu-workers.nodeCount", 2, 1, 3),
			recoveryNumber(nameStorageCeiling, "storage.ceilingGiB", 200, 100, 300),
			recoveryMap(recoveryLabel, "nodePools.id=gpu-workers.labels", "team", "zone", "tier"),
			recoveryTaints(), groupList, tags, recoveryVersion(),
		},
		ownership.InstanceGroup: {
			recoveryNumber(recoveryGroupSize, "nodePools.nodePool=gpu-workers.desiredCount", 2, 1, 4),
		},
		ownership.FileStore: {
			recoveryNumber(nameCapacityGiB, "capacityGiB", 1024, 512, 3072),
			recoveryConsumers(),
		},
		ownership.Network:           {tags},
		ownership.Subnet:            {}, // Recovery only compares settings; there is no update API.
		ownership.SecurityGroup:     {tags, recoveryRules(nameIngress), recoveryRules(nameEgress)},
		ownership.VPCPeering:        {}, // Recovery only compares settings; there is no update API.
		ownership.VPCSecurityGroups: {groupList},
		ownership.Webhook: {
			// The proof can rotate the signing secret and control overlap. URL
			// and event types are fixed. The version input is a Terraform
			// trigger, so it has no live value of its own.
			{config: nameSecretWO, live: nameSecretWO, values: []recoveryConfigValue{
				{"same", strings.Repeat("a", 32)}, {"changed", strings.Repeat("b", 32)}, {"omitted", nil},
			}},
			{config: "rotation_overlap", live: "rotation_overlap", values: []recoveryConfigValue{
				{"same", true}, {"changed", false}, {"omitted", nil},
			}},
		},
		ownership.Project: {},
	}
	for _, kind := range []string{
		ownership.Cluster, ownership.InstanceGroup, ownership.FileStore, ownership.Network, ownership.SecurityGroup, ownership.Project,
	} {
		out[kind] = append(out[kind],
			recoveryScalar(nameDisplayName, "displayName", "original name", "changed name"),
			recoveryScalar(nameDescription, "description", "original description", "changed description"))
	}
	return out
}

func recoveryScalar(config, live string, baseline, changed any) recoverySetting {
	return recoverySetting{config: config, live: live, values: []recoveryConfigValue{
		{"same", baseline}, {"changed", changed}, {"omitted", nil},
	}}
}

func recoveryNumber(config, live string, baseline, smaller, larger float64) recoverySetting {
	return recoverySetting{config: config, live: live, reduction: true, values: []recoveryConfigValue{
		{"same", baseline}, {"smaller", smaller}, {"larger", larger}, {"omitted", nil},
	}}
}

func recoveryList(config, live string, reduction bool, before, fewer, changed, more []any) recoverySetting {
	return recoverySetting{config: config, live: live, reduction: reduction, values: []recoveryConfigValue{
		{"same", before}, {"fewer", fewer}, {"changed entry", changed}, {"more", more}, {"omitted", nil},
	}}
}

func recoveryMap(config, live, first, second, extra string) recoverySetting {
	entries := func(pairs ...string) map[string]any {
		out := make(map[string]any, len(pairs)/2)
		for i := 0; i < len(pairs); i += 2 {
			out[pairs[i]] = pairs[i+1]
		}
		return out
	}
	return recoverySetting{config: config, live: live, reduction: true, values: []recoveryConfigValue{
		{"same", entries(first, "blue", second, "west")},
		{"fewer", entries(first, "blue")},
		{"changed entry", entries(first, "green", second, "west")},
		{"more", entries(first, "blue", second, "west", extra, "batch")},
		{"omitted", nil},
	}, compare: func(raw any) any {
		return recoveryKeyedValues(recoveryObject(raw))
	}}
}

func recoveryKeyedValues(obj map[string]any) map[string]any {
	out := maps.Clone(obj)
	for key := range out {
		if isOwnershipTag(key) {
			delete(out, key)
		}
	}
	return out
}

func recoveryRules(direction string) recoverySetting {
	rule := func(name, port string) map[string]any {
		config := ruleTo(port)
		config["name"] = direction + "-" + name
		return config
	}
	before := []any{rule("first", "22"), rule("second", "53")}
	changed := rule("first", "2222")
	field := recoveryList(direction, "rules."+direction, true, before, before[1:], append([]any{changed}, before[1:]...),
		append(slices.Clone(before), rule("third", "443")))
	field.compare = func(raw any) any {
		rules := recoveryWireList(raw, map[string]string{
			"sourcePrefix": "source_prefix", "destinationPrefix": "destination_prefix",
			"sourcePortRange": "source_port_range", "destinationPortRange": "destination_port_range",
		})
		out := make([]any, 0, len(rules))
		for _, rule := range rules {
			out = append(out, rule)
		}
		return out
	}
	return field
}

func recoveryTaints() recoverySetting {
	taint := func(key, value string) any {
		return map[string]any{"key": key, "value": value, "effect": "NoSchedule"}
	}
	first, second := taint("batch", "blue"), taint("zone", "west")
	return recoveryList(recoveryTaint, "nodePools.id=gpu-workers.taints", true,
		[]any{first, second}, []any{second}, []any{taint("batch", "green"), second}, []any{first, taint("tier", "low"), second})
}

func recoveryConsumers() recoverySetting {
	consumer := func(mount string) map[string]any {
		return map[string]any{"type": "ipAddress", "access_level": "rw", "mount_path": mount}
	}
	one, two, three := "10.0.0.4", "10.0.0.5", "10.0.0.6"
	first, second := consumer("/mnt/first"), consumer("/mnt/second")
	return recoverySetting{config: nameConsumers, live: "consumers", reduction: true, values: []recoveryConfigValue{
		{"same", map[string]any{one: first, two: second}},
		{"fewer", map[string]any{one: first}},
		{"changed entry", map[string]any{one: consumer("/mnt/changed"), two: second}},
		{"more", map[string]any{one: first, two: second, three: consumer("/mnt/third")}},
		{"omitted", nil},
	}, compare: func(raw any) any {
		list := recoveryWireList(raw, map[string]string{"accessLevel": "access_level", "mountPath": "mount_path"})
		out := map[string]any{}
		for _, item := range list {
			ref := fmt.Sprint(item["ref"])
			delete(item, "ref")
			out[ref] = item
		}
		return out
	}}
}

func recoveryWireList(raw any, keys map[string]string) []map[string]any {
	list := recoveryArray(raw)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		obj := recoveryObject(item)
		row := make(map[string]any, len(obj))
		for key, value := range obj {
			if name, ok := keys[key]; ok {
				key = name
			}
			row[key] = value
		}
		out = append(out, row)
	}
	return out
}

func recoveryVersion() recoverySetting {
	path := ownedRegionPath + "/compute/cluster-types/gpu-training/versions/"
	return recoveryScalar(nameClusterType, "clusterType",
		path+"22222222-2222-2222-2222-222222222222", path+"33333333-3333-3333-3333-333333333333")
}

func recoveryFixture(t *testing.T, n int, kind string, proof ownership.Proof, phase recoveryPhase, fields []recoverySetting) (*ownedWorld, map[string]any) {
	t.Helper()
	live := ownership.Absent
	if kind == ownership.VPCSecurityGroups {
		live = ownership.Ready
	}
	w := startAt(t, kind, ownership.NoRow, live, proof, n)
	w.kind.config = maps.Clone(w.kind.config)
	// A slow subnet create uses a fake marker as its name. This fixture
	// leaves display_name unset, so do not expose the marker as user text.
	w.p.keepMarkers = kind != ownership.Subnet || phase != recoveryChanging
	original := make(map[string]any, len(fields))
	for _, field := range fields {
		baseline := field.values[0].value
		setRecoveryValue(w.kind.config, field.config, baseline)
		original[field.config] = baseline
	}

	// Two configured pools make "fewer pools" distinct from omitting the
	// whole map. The control plane is fixed at one on this ClusterType.
	switch kind {
	case ownership.Cluster:
		setRecoveryValue(w.kind.config, "node_pool.control-plane.node_count", 1)
	case ownership.InstanceGroup:
		setRecoveryValue(w.kind.config, "node_pool.control-plane.size", 1)
	}
	if kind == ownership.Cluster || kind == ownership.VPCSecurityGroups {
		if kind == ownership.Cluster {
			w.securityGroup("guard")
			w.securityGroup(othersGroup)
		}
		w.securityGroup("extra")
	}
	if kind == ownership.VPCSecurityGroups {
		seedRecoveryBinding(w, phase, original)
	} else {
		seedRecoveryObject(w, phase, original)
	}
	w.p.forget()
	initial := phase
	if kind == ownership.VPCSecurityGroups && phase == recoveryChanging {
		initial = recoveryReady
	}
	checkRecoveryPhase(t, w, initial)
	return w, original
}

func seedRecoveryObject(w *ownedWorld, phase recoveryPhase, original map[string]any) {
	w.t.Helper()
	w.cell.Live = ownership.Ready
	switch phase {
	case recoveryChanging:
		w.cell.Live = ownership.Creating
	case recoveryFailed:
		switch w.cell.Kind.Name {
		case ownership.Webhook:
		case ownership.Cluster, ownership.Subnet, ownership.FileStore:
			w.cell.Live = ownership.FailedCreate
		default:
			w.cell.Live = ownership.FailedUnknown
		}
	}

	// Seed using real requests and keep user tags for the UID-only cases.
	if w.cell.Kind.Name == ownership.Webhook {
		w.kind.config[nameSecretWO] = strings.Repeat("c", 32)
	}
	w.seed()
	w.p.showTheTruth()
	if w.cell.Kind.Name == ownership.Webhook {
		w.p.must(http.MethodPost, w.path()+"/rotate", map[string]any{"secret": original[nameSecretWO], "overlap": true})
		w.config[nameSecretWO] = original[nameSecretWO]
	}
	if w.cell.Live == ownership.Creating || w.failsAtOnce() {
		if _, hasName := original[nameDisplayName]; hasName {
			// The earlier simulated failure or delay needs the fake's marker
			// in the display name. Use that name as the live baseline.
			original[nameDisplayName] = w.live()["displayName"]
			w.config[nameDisplayName] = original[nameDisplayName]
		}
	}
	if w.cell.Kind.Name == ownership.Webhook && phase == recoveryFailed {
		// Disabled delivery is a list-only state. Show it through the
		// existing response shaper because the fake's owner-only disable
		// endpoint is unavailable through this fixture's service account.
		w.p.reshaped = map[string]func(map[string]any){w.kind.collection: func(page map[string]any) {
			for _, item := range recoveryArray(page["subscriptions"]) {
				if sub := recoveryObject(item); sub != nil {
					sub["is_active"] = false
				}
			}
		}}
	}
	if phase == recoveryFailedChange {
		seedRecoveryFailedChange(w, original)
	}
}

func seedRecoveryFailedChange(w *ownedWorld, original map[string]any) {
	w.t.Helper()
	switch w.cell.Kind.Name {
	case ownership.Cluster:
		w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": "fake-pool-metadata-fails"})
		w.p.must(http.MethodPatch, w.path(), map[string]any{"nodePools": []any{
			map[string]any{"id": recoveryWorker, "labels": map[string]string{"failure": "unapplied"}},
		}})
		w.p.await(w.path(), settledState)
		w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": original[nameDisplayName]})
	case ownership.InstanceGroup:
		w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": "fake-scale-refused-unchanged"})
		w.p.must(http.MethodPost, w.path()+"/scale", map[string]any{"nodePools": []any{
			map[string]any{"nodePool": recoveryWorker, "size": 3},
		}})
		w.p.await(w.path(), settledState)
		w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": original[nameDisplayName]})
		original[recoveryGroupSize] = recoveryAt(w.live(), "nodePools.nodePool=gpu-workers.desiredCount")
		setRecoveryValue(w.config, recoveryGroupSize, original[recoveryGroupSize])
	case ownership.FileStore:
		w.p.must(http.MethodPatch, w.path(), map[string]any{"displayName": "fake-expansion-fails-once"})
		w.p.must(http.MethodPatch, w.path(), map[string]any{"capacityGiB": 2048})
		for range 100 {
			got := w.p.must(http.MethodGet, w.path(), nil)
			if recoveryAt(got, "operation.status") == failedState {
				break
			}
		}
		original[nameDisplayName] = "fake-expansion-fails-once"
		original[nameCapacityGiB] = float64(2048)
		w.set(map[string]any{nameDisplayName: original[nameDisplayName], nameCapacityGiB: 2048})
	}
}

func seedRecoveryBinding(w *ownedWorld, phase recoveryPhase, original map[string]any) {
	w.t.Helper()
	groups := original[nameSecurityGroups]
	if phase == recoveryFailed {
		w.securityGroup(recoveryFailedGroup)
		groups = []any{"guard", recoveryFailedGroup}
		original[nameSecurityGroups] = groups
	}
	w.p.must(http.MethodPost, w.path(), map[string]any{"securityGroups": groups})
	state := settledState
	if phase == recoveryFailed {
		state = failedState
	}
	w.p.await(w.path(), state)
	w.config = w.current()
	w.config[nameSecurityGroups] = groups
}

func checkRecoveryPhase(t *testing.T, w *ownedWorld, phase recoveryPhase) {
	t.Helper()
	obj := w.live()
	state := obj["state"]
	switch w.cell.Kind.Name {
	case ownership.Project:
		state = obj["status"]
	case ownership.Webhook:
		active := obj["is_active"]
		if w.p.reshaped[w.kind.collection] != nil {
			active = false
		}
		if active == (phase == recoveryReady) {
			return
		}
	}
	op := recoveryAt(obj, "operation.status")
	switch phase {
	case recoveryReady:
		if state == settledState && op != failedState {
			return
		}
	case recoveryFailedChange:
		if state == settledState && (op == failedState || obj["stateReason"] == "INSUFFICIENT_CAPACITY") {
			return
		}
	case recoveryFailed:
		if state == failedState {
			return
		}
	case recoveryChanging:
		if state == creatingState || state == updatingState {
			return
		}
	}
	t.Fatalf("fixture: expected %s at apply, got state=%v operation=%v reason=%v", phase, state, op, obj["stateReason"])
}
