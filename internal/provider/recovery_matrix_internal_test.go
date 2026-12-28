package provider

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

type recoveryPhase string

const (
	recoveryReady        recoveryPhase = "ready"
	recoveryFailedChange recoveryPhase = "active with failed change"
	recoveryFailed       recoveryPhase = "failed"
	recoveryChanging     recoveryPhase = "still changing"
)

type recoverySetting struct {
	config, live string // Dotted paths. A live path can select an array member by "field=value".
	values       []recoveryConfigValue
	compare      func(any) any // Convert the wire value to the configuration's shape.
	reduction    bool          // Numeric decrease or removal of an entry.
}

type recoveryConfigValue struct {
	name  string
	value any
}

// TestRecoveryWithChangedConfiguration crosses live lifecycle and proof with
// one change to the original configuration at a time. Every case starts with
// its own fake and no state row.
func TestRecoveryWithChangedConfiguration(t *testing.T) {
	skipCaseTableUnderRace(t)
	t.Parallel()
	settings := recoverySettings()
	// Each fake has its own data. Use a distinct scope and ID as well so
	// package-wide ownership lookups cannot confuse rows from two cells.
	var nextScope atomic.Int64
	for _, kind := range ownership.Kinds() {
		t.Run(kind.Name, func(t *testing.T) {
			t.Parallel()
			fields, covered := settings[kind.Name]
			if !covered {
				t.Fatalf("the recovery settings of %s have not been classified", kind.Name)
			}
			for _, proof := range recoveryProofs(kind) {
				for _, phase := range recoveryPhases(kind.Name) {
					prefix := recoveryProofName(proof) + "/" + string(phase) + "/"
					t.Run(prefix+"same", func(t *testing.T) {
						t.Parallel()
						runRecovery(t, int(nextScope.Add(1)), kind.Name, proof, phase, fields, "", recoveryConfigValue{name: "same"})
					})
					if kind.Name == ownership.Cluster || kind.Name == ownership.InstanceGroup {
						t.Run(prefix+"node_pool/omitted", func(t *testing.T) {
							t.Parallel()
							runRecovery(t, int(nextScope.Add(1)), kind.Name, proof, phase, fields, nameNodePool, recoveryConfigValue{name: "omitted"})
						})
					}
					for _, field := range fields {
						for _, change := range field.values[1:] {
							t.Run(prefix+field.config+"/"+change.name, func(t *testing.T) {
								t.Parallel()
								runRecovery(t, int(nextScope.Add(1)), kind.Name, proof, phase, fields, field.config, change)
							})
						}
					}
				}
			}
		})
	}
}

func recoveryProofs(kind ownership.Kind) []ownership.Proof {
	// The binding lacks both proof attributes. Its recovery writes to the
	// configured VPC and plans that VPC's UID. Instance groups and webhooks
	// lack create_token. File stores and projects prove the token by derived ID.
	if !kind.Creates {
		return []ownership.Proof{ownership.NoProof}
	}
	proofs := []ownership.Proof{ownership.UIDProof}
	switch {
	case kind.Tagged:
		proofs = append(proofs, ownership.TokenProof)
	case kind.TakesToken():
		proofs = append(proofs, ownership.DerivedProof)
	}
	return proofs
}

func recoveryProofName(proof ownership.Proof) string {
	switch proof {
	case ownership.TokenProof, ownership.DerivedProof:
		return createTokenAttribute
	case ownership.NoProof:
		return "configured VPC UID"
	default:
		return string(proof)
	}
}

func recoveryPhases(kind string) []recoveryPhase {
	switch kind {
	case ownership.Project:
		// Project creation is synchronous. Metadata changes have no operation.
		return []recoveryPhase{recoveryReady}
	case ownership.Webhook:
		// The subscription API has synchronous writes and no lifecycle
		// operation. Disabled delivery is covered as its failed state.
		return []recoveryPhase{recoveryReady, recoveryFailed}
	case ownership.Cluster, ownership.InstanceGroup, ownership.FileStore:
		return []recoveryPhase{recoveryReady, recoveryFailedChange, recoveryFailed, recoveryChanging}
	default:
		// Network metadata has no async change. Subnets and peerings have no
		// update API. A security group or VPC whose render fails reports
		// failed, rather than active with a failed operation.
		return []recoveryPhase{recoveryReady, recoveryFailed, recoveryChanging}
	}
}

func runRecovery(t *testing.T, n int, kind string, proof ownership.Proof, phase recoveryPhase, fields []recoverySetting, changed string, variant recoveryConfigValue) {
	t.Helper()
	w, original := recoveryFixture(t, n, kind, proof, phase, fields)
	value := variant.value
	if kind == ownership.VPCSecurityGroups && phase == recoveryFailed && value != nil {
		groups, ok := value.([]any)
		if !ok {
			t.Fatalf("binding groups are %T", value)
		}
		groups = slices.Clone(groups)
		for i, group := range groups {
			if group == othersGroup {
				groups[i] = recoveryFailedGroup
			}
		}
		value = groups
	}
	if changed != "" {
		switch {
		case value == nil && (changed == recoveryCount || changed == recoveryGroupSize):
			setRecoveryValue(w.config, nameNodePool+"."+recoveryWorker, nil)
		default:
			setRecoveryValue(w.config, changed, value)
		}
	}
	if changed == nameSecretWO {
		switch value {
		case nil:
			delete(w.config, "secret_wo_version")
		default:
			w.config["secret_wo_version"] = 2
		}
	}

	before := w.live()
	if kind == ownership.Webhook {
		before[nameSecretWO] = original[nameSecretWO]
		before["rotation_overlap"] = before["previous_secret_expires_at"] != nil
	}
	want := maps.Clone(original)
	if changed != "" && value != nil {
		want[changed] = value
	}
	checkRecoveryValues(t, fields, before, original, "fixture")

	omitted := recoveryOmittedValues(original, changed, value)
	var observations struct {
		sync.Mutex
		live []map[string]any
	}
	w.p.afterMutation = func() {
		observations.Lock()
		defer observations.Unlock()
		observations.live = append(observations.live, w.live())
	}

	core := w.core()
	run := core.start()
	var done coreRun
	var saved change
	if core.check(run, &done) {
		plan, ok := core.plan(run, nil, &done)
		saved = plan
		if ok {
			w.planned()
			if kind == ownership.VPCSecurityGroups && phase == recoveryChanging {
				w.p.must(http.MethodPost, w.path(), map[string]any{"securityGroups": original[nameSecurityGroups]})
			}
			checkRecoveryPhase(t, w, phase)
			// Even the changing fixtures settle after a fixed number of reads.
			// This deadline only bounds a stuck test, including under -race.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			core.carryOut(ctx, saved, &done)
		}
	} else if value != nil || !slices.Contains([]string{nameCapacityGiB, nameClusterType, nameSecurityGroups}, changed) {
		t.Errorf("configuration failed validation: %q", done.planErrs)
	}

	checkRecoveryNoRemovalWarning(t, variant.name, done.planWarns)
	writes := w.p.sent()
	for _, write := range writes {
		if write == http.MethodDelete+" "+w.path() {
			t.Errorf("rule 1: recovery sent %s", write)
		}
	}
	after := w.live()
	if kind == ownership.Webhook {
		checkRecoveryRotation(t, w, before, after, done.planWarns)
	}
	if w.liveUID() != w.uid {
		t.Errorf("rule 1: recovery changed the live identity from %q to %q", w.uid, w.liveUID())
	}
	observations.Lock()
	seen := slices.Clone(observations.live)
	observations.Unlock()
	previous := before
	for _, observed := range append(seen, after) {
		checkRecoveryReductions(t, w, fields, previous, observed, saved.plan.state, done.planWarns)
		if kind != ownership.Webhook {
			checkRecoveryValues(t, fields, observed, omitted, "rule 3: omitted value")
		}
		previous = observed
	}
	if kind == ownership.Webhook {
		checkRecoveryValues(t, fields, after, omitted, "rule 3: omitted value")
	}
	if done.failed() {
		if phase == recoveryReady && changed == "" {
			t.Errorf("unchanged ready recovery refused: plan errors=%q, apply errors=%q", done.planErrs, done.applyErrs)
		}
		checkRecoveryRefusal(t, w, core, phase, writes, done)
		return
	}
	if done.row == nil || done.row.tainted || w.boundTo(done.row) != w.uid {
		t.Fatalf("rule 5: successful recovery did not save a clean row for %q", w.uid)
	}
	checkRecoveryValues(t, fields, after, want, "rule 5: live values after apply")
	checkRecoveryNextPlan(t, core, done.row, omittedPath(changed, variant.name))
}

func recoveryOmittedValues(original map[string]any, changed string, value any) map[string]any {
	if changed == "" || value != nil {
		return nil
	}
	switch changed {
	case nameNodePool, recoveryCount, recoveryGroupSize:
		out := make(map[string]any)
		for field, value := range original {
			if strings.HasPrefix(field, nameNodePool+".") {
				out[field] = value
			}
		}
		return out
	default:
		return map[string]any{changed: original[changed]}
	}
}

func setRecoveryValue(config map[string]any, path string, value any) {
	head, tail, nested := strings.Cut(path, ".")
	if nested {
		child := maps.Clone(recoveryObject(config[head]))
		if child == nil {
			child = map[string]any{}
		}
		setRecoveryValue(child, tail, value)
		config[head] = child
		return
	}
	if value == nil {
		delete(config, head)
		return
	}
	config[head] = value
}

func recoveryObject(value any) map[string]any {
	if obj, ok := value.(map[string]any); ok {
		return obj
	}
	return nil
}

func recoveryArray(value any) []any {
	if list, ok := value.([]any); ok {
		return list
	}
	return nil
}

func recoveryAt(root any, path string) any {
	for part := range strings.SplitSeq(path, ".") {
		if key, value, lookup := strings.Cut(part, "="); lookup {
			rows := recoveryArray(root)
			i := slices.IndexFunc(rows, func(row any) bool {
				return recoveryObject(row)[key] == value
			})
			if i < 0 {
				return nil
			}
			root = rows[i]
			continue
		}
		root = recoveryObject(root)[part]
	}
	return root
}

func (f recoverySetting) read(object map[string]any) any {
	got := recoveryAt(object, f.live)
	if f.compare != nil {
		return f.compare(got)
	}
	return got
}

func checkRecoveryValues(t *testing.T, fields []recoverySetting, object map[string]any, want map[string]any, what string) {
	t.Helper()
	for _, field := range fields {
		if expected, checked := want[field.config]; checked {
			if got := field.read(object); !reflect.DeepEqual(got, expected) {
				message := fmt.Sprintf("%s: %s = %v, want %v", what, field.config, got, expected)
				if field.config == nameSecretWO {
					message = what + ": the signing secret differs"
				}
				if what == "fixture" {
					t.Fatal(message)
				}
				t.Error(message)
			}
		}
	}
}

func checkRecoveryReductions(t *testing.T, w *ownedWorld, fields []recoverySetting, before, after map[string]any, plan tftypes.Value, warnings []string) {
	t.Helper()
	checkRecoveryPools(t, w, before, after, plan, warnings)
	for _, field := range fields {
		if !field.reduction || field.config == recoveryGroupSize {
			continue
		}
		old, newValue := field.read(before), field.read(after)
		for _, removed := range recoveryRemovals(old, newValue) {
			if !recoveryPlanNamesReduction(w, field.config, removed, plan, warnings) {
				t.Errorf("rule 2: %s removed %s (live %v -> %v), original plan warnings=%q, writes=%v",
					field.config, removed, old, newValue, warnings, w.p.sent())
			}
		}
	}
}

// Check the pools outside configuration too. An instance group's desired
// count and its held-host count can disagree after a failed scale.
func checkRecoveryPools(t *testing.T, w *ownedWorld, before, after map[string]any, plan tftypes.Value, warnings []string) {
	t.Helper()
	kind := w.cell.Kind.Name
	if kind != ownership.Cluster && kind != ownership.InstanceGroup {
		return
	}
	live := recoveryPools(kind, after)
	for id, pool := range recoveryPools(kind, before) {
		next, found := live[id]
		if !found {
			t.Errorf("rule 2: pool %q disappeared, original plan warnings=%q, writes=%v", id, warnings, w.p.sent())
			continue
		}
		// The worker count on clusters already has a configured field check.
		if pool.hasHeld && next.hasHeld && next.held < pool.held && (kind != ownership.Cluster || id != recoveryWorker) {
			reduction := fmt.Sprintf("from %g to %g", pool.held, next.held)
			if !recoveryPlanNamesReduction(w, nameNodePool+"."+id, reduction, plan, warnings) {
				t.Errorf("rule 2: pool %q lost nodes %s, original plan warnings=%q, writes=%v", id, reduction, warnings, w.p.sent())
			}
		}
	}
}

type recoveryPool struct {
	held    float64
	hasHeld bool
}

func recoveryPools(kind string, object map[string]any) map[string]recoveryPool {
	rows := recoveryArray(object["nodePools"])
	out := make(map[string]recoveryPool, len(rows))
	for _, row := range rows {
		pool := recoveryObject(row)
		id := fmt.Sprint(pool["id"])
		count, known := pool["nodeCount"].(float64)
		if kind == ownership.InstanceGroup {
			id = fmt.Sprint(pool["nodePool"])
			ready, readyKnown := pool["readyCount"].(float64)
			pending, pendingKnown := pool["notReadyCount"].(float64)
			count, known = ready+pending, readyKnown && pendingKnown
		}
		out[id] = recoveryPool{count, known}
	}
	return out
}

func recoveryRemovals(before, after any) []string {
	switch before := before.(type) {
	case float64:
		next, known := after.(float64)
		if !known || next < before {
			return []string{fmt.Sprintf("from %g to %g", before, next)}
		}
	case []any:
		next := recoveryArray(after)
		var gone []string
		for _, entry := range before {
			id := recoveryEntryID(entry)
			if !slices.ContainsFunc(next, func(v any) bool { return recoveryEntryID(v) == id }) {
				gone = append(gone, id)
			}
		}
		return gone
	case map[string]any:
		next := recoveryObject(after)
		var gone []string
		for _, key := range slices.Sorted(maps.Keys(before)) {
			if _, present := next[key]; !present {
				gone = append(gone, key)
			}
		}
		return gone
	}
	return nil
}

func recoveryPlanNamesReduction(w *ownedWorld, field, reduction string, plan tftypes.Value, warnings []string) bool {
	if field == recoveryCount && plan.Type() != nil && !plan.IsNull() {
		named := "gpu-workers " + reduction + " in the cluster with the uid " + w.uid
		if strings.Contains(rowText(w.t, &coreRow{value: plan}, takeoverShrinkAttribute), named) {
			return true
		}
	}
	// A create plan's configured target, without the live baseline, does
	// not show a reduction. Require the warning to name the field and the
	// removed entry (or both counts), and to say that the apply removes it.
	return slices.ContainsFunc(warnings, func(warning string) bool {
		lower := strings.ToLower(warning)
		return strings.Contains(warning, field) && strings.Contains(warning, reduction) &&
			(strings.Contains(lower, "remov") || strings.Contains(lower, "lower") || strings.Contains(lower, "drop"))
	})
}

func recoveryEntryID(entry any) string {
	if obj, ok := entry.(map[string]any); ok {
		if name, ok := obj["name"].(string); ok {
			return name
		}
		return fmt.Sprint(obj["key"], "/", obj["effect"])
	}
	return fmt.Sprint(entry)
}

func checkRecoveryRotation(t *testing.T, w *ownedWorld, before, after map[string]any, warnings []string) {
	t.Helper()
	if after == nil {
		return
	}
	after[nameSecretWO] = before[nameSecretWO]
	after["rotation_overlap"] = after["previous_secret_expires_at"] != nil
	if before["secret_version"] == after["secret_version"] {
		return
	}
	if w.p.posted.path != w.path()+"/rotate" {
		t.Error("rule 5: the secret version changed without a recorded rotation")
		return
	}
	// The fake installs the exact secret in the accepted rotation, as
	// confirmed by the increased secret_version on the same subscription.
	after[nameSecretWO] = w.p.posted.body["secret"]
	if before["previous_secret_expires_at"] != nil && !slices.ContainsFunc(warnings, func(warning string) bool {
		return strings.Contains(warning, "drops the secret the last rotation parked") &&
			strings.Contains(warning, fmt.Sprint(before["previous_secret_expires_at"]))
	}) {
		t.Error("rule 2: rotation dropped the previously parked signing secret without naming it in the plan")
	}
	if after["rotation_overlap"] == false && !slices.ContainsFunc(warnings, func(warning string) bool {
		return strings.Contains(warning, "drops the current signing secret")
	}) {
		t.Error("rule 2: rotation dropped the current signing-secret version without naming it in the plan")
	}
}
