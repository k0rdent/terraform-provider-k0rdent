package fake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
)

// The labels and taints a create or a `nodePools` change sends, and how
// updateCluster admits, shows and settles that change.

// poolMetadataSent is one request entry's labels and taints. A nil field was
// left out of the entry.
type poolMetadataSent struct {
	labels *map[string]string
	taints *[]fakeTaint
}

func (s poolMetadataSent) empty() bool { return s.labels == nil && s.taints == nil }

// decodePoolMetadata reads an entry's labels and taints. `null` is refused,
// as the contract refuses it on create and update alike.
func decodePoolMetadata(field string, labels, taints json.RawMessage) (poolMetadataSent, string) {
	var sent poolMetadataSent
	if labels != nil {
		if string(labels) == "null" {
			return sent, field + ".labels: null is refused; send {} for none"
		}
		var m map[string]string
		if err := strictJSON(labels, &m); err != nil {
			return sent, field + ".labels: " + err.Error()
		}
		sent.labels = &m
	}
	if taints != nil {
		if string(taints) == "null" {
			return sent, field + ".taints: null is refused; send [] for none"
		}
		var t []fakeTaint
		if err := strictJSON(taints, &t); err != nil {
			return sent, field + ".taints: " + err.Error()
		}
		sent.taints = &t
	}
	return sent, ""
}

// nullAt names the first null inside a request's `nodePools`, or "" when
// there is none. No member of the create or update entries is nullable, so
// the platform refuses a null rather than reading it as left out.
func nullAt(field string, raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	return firstNull(field, v)
}

func firstNull(field string, v any) string {
	switch v := v.(type) {
	case nil:
		return field
	case []any:
		for i, item := range v {
			if at := firstNull(fmt.Sprintf("%s[%d]", field, i), item); at != "" {
				return at
			}
		}
	case map[string]any:
		for _, key := range sortedMapKeys(v) {
			if at := firstNull(field+"."+key, v[key]); at != "" {
				return at
			}
		}
	}
	return ""
}

// createPoolEntry is one entry of a create's `nodePools`.
type createPoolEntry struct {
	ID        string          `json:"id"`
	NodeCount *int            `json:"nodeCount"`
	Labels    json.RawMessage `json:"labels"`
	Taints    json.RawMessage `json:"taints"`
}

// decodeCreatePools reads a create's `nodePools`, absent as none. It writes
// the refusal.
func decodeCreatePools(w http.ResponseWriter, raw json.RawMessage) ([]createPoolEntry, bool) {
	if raw == nil {
		return nil, true
	}
	if at := nullAt("nodePools", raw); at != "" {
		metadataError(w, at+": null is refused")
		return nil, false
	}
	var entries []createPoolEntry
	if err := strictJSON(raw, &entries); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: nodePools: "+err.Error())
		return nil, false
	}
	return entries, true
}

// repeatedPool refuses a second entry for one pool, on create and update
// alike, and records the first.
func repeatedPool(field, id string, seen map[string]bool) string {
	if seen[id] {
		return fmt.Sprintf("%s.id %q is repeated", field, id)
	}
	seen[id] = true
	return ""
}

func strictJSON(data []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(into)
}

// validate checks what an entry sends as createClusterType checks a pool's
// labels and taints: a non-empty set only on a worker pool.
func (s poolMetadataSent) validate(field string, role string, isK8s bool) string {
	pool := fakePool{role: role}
	if s.labels != nil {
		pool.labels = *s.labels
	}
	if s.taints != nil {
		pool.taints = *s.taints
	}
	return validatePoolMetadata(field, pool, isK8s)
}

// over is current with each field the entry sends replaced as a whole.
func (s poolMetadataSent) over(current fakePoolMetadata) fakePoolMetadata {
	next := fakePoolMetadata{labels: maps.Clone(current.labels), taints: slices.Clone(current.taints)}
	if s.labels != nil {
		next.labels = maps.Clone(*s.labels)
	}
	if s.taints != nil {
		next.taints = slices.Clone(*s.taints)
	}
	return next
}

// changes is the entry with each field equal to current left out: the
// platform skips an entry equal to the pool's current set.
func (s poolMetadataSent) changes(current fakePoolMetadata) poolMetadataSent {
	if s.labels != nil && maps.Equal(*s.labels, current.labels) {
		s.labels = nil
	}
	if s.taints != nil && sameTaints(*s.taints, current.taints) {
		s.taints = nil
	}
	return s
}

func sameTaints(a, b []fakeTaint) bool {
	if len(a) != len(b) {
		return false
	}
	ordered := func(t []fakeTaint) []fakeTaint {
		out := slices.Clone(t)
		slices.SortFunc(out, compareTaints)
		return out
	}
	return slices.EqualFunc(ordered(a), ordered(b), func(x, y fakeTaint) bool {
		return x.Key == y.Key && x.Effect == y.Effect && stringOr(x.Value) == stringOr(y.Value)
	})
}

func compareTaints(a, b fakeTaint) int {
	if a.Key != b.Key {
		return strings.Compare(a.Key, b.Key)
	}
	return strings.Compare(a.Effect, b.Effect)
}

func (c *cluster) poolRole(id string) string {
	for _, pool := range poolsForVersion(c.ct, c.version) {
		if pool.id == id {
			return pool.role
		}
	}
	return ""
}

type poolUpdateEntry struct {
	ID        string          `json:"id"`
	NodeCount json.RawMessage `json:"nodeCount"`
	Labels    json.RawMessage `json:"labels"`
	Taints    json.RawMessage `json:"taints"`
}

// patchPoolEntries reads an updateCluster body's `nodePools`: nil when the
// body leaves it out. A field present beside it is refused, even a null one,
// except the deprecated `kubernetesVersion`, which the platform ignores. It
// writes the refusal.
func patchPoolEntries(w http.ResponseWriter, raw []byte) (*[]poolUpdateEntry, bool) {
	var present map[string]json.RawMessage
	if err := json.Unmarshal(raw, &present); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: "+err.Error())
		return nil, false
	}
	list, sent := present["nodePools"]
	if !sent {
		return nil, true
	}
	for _, field := range sortedMapKeys(present) {
		if field != "nodePools" && field != "kubernetesVersion" {
			metadataError(w, "nodePools cannot be combined with other fields in one PATCH; send it on its own")
			return nil, false
		}
	}
	if at := nullAt("nodePools", list); at != "" {
		metadataError(w, at+": null is refused")
		return nil, false
	}
	var entries []poolUpdateEntry
	if err := strictJSON(list, &entries); err != nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "cannot decode the request body: nodePools: "+err.Error())
		return nil, false
	}
	return &entries, true
}

// admitPoolMetadata checks an updateCluster `nodePools` list against the
// cluster and returns the changes it makes, by pool. It writes the refusal.
func (c *cluster) admitPoolMetadata(w http.ResponseWriter, entries []poolUpdateEntry) (map[string]poolMetadataSent, bool) {
	if len(entries) == 0 {
		metadataError(w, "nodePools must list at least one pool")
		return nil, false
	}
	changes := make(map[string]poolMetadataSent, len(entries))
	seen := make(map[string]bool, len(entries))
	for i, entry := range entries {
		msg := c.poolEntryRefusal(fmt.Sprintf("nodePools[%d]", i), entry, seen)
		var sent poolMetadataSent
		if msg == "" {
			sent, msg = decodePoolMetadata(fmt.Sprintf("nodePools[%d]", i), entry.Labels, entry.Taints)
		}
		if msg == "" {
			msg = c.poolMetadataRefusal(fmt.Sprintf("nodePools[%d]", i), entry.ID, sent)
		}
		if msg != "" {
			metadataError(w, msg)
			return nil, false
		}
		if change := sent.changes(c.poolMetadata[entry.ID]); !change.empty() {
			changes[entry.ID] = change
		}
	}
	return changes, true
}

func (c *cluster) poolEntryRefusal(field string, entry poolUpdateEntry, seen map[string]bool) string {
	if _, known := c.pools[entry.ID]; !known {
		return fmt.Sprintf("%s.id %q names no node pool of this cluster", field, entry.ID)
	}
	if msg := repeatedPool(field, entry.ID, seen); msg != "" {
		return msg
	}
	switch {
	case entry.NodeCount != nil:
		return field + ".nodeCount is refused here; node counts change through scaleCluster"
	case entry.Labels == nil && entry.Taints == nil:
		return field + " sets neither labels nor taints"
	}
	return ""
}

func (c *cluster) poolMetadataRefusal(field, id string, sent poolMetadataSent) string {
	if msg := sent.validate(field, c.poolRole(id), !c.version.bmaasOnly); msg != "" {
		return msg
	}
	current := c.poolMetadata[id]
	if sent.labels == nil && machineReservedSchedulingKey(fakePoolMetadata{labels: current.labels}) != "" {
		return fmt.Sprintf("%s leaves out labels, and the pool's current labels carry a key reserved on its machines", field)
	}
	if sent.taints == nil && machineReservedSchedulingKey(fakePoolMetadata{taints: current.taints}) != "" {
		return fmt.Sprintf("%s leaves out taints, and the pool's current taints carry a key reserved on its machines", field)
	}
	return ""
}

// addLegacyReservedTaint gives cpu-workers, when the type has it, a taint key
// reserved on its machines. Admission refuses such a key now, so only a
// cluster built from a ClusterType stored before that check has one.
func addLegacyReservedTaint(pools map[string]fakePoolMetadata) {
	pool, ok := pools["cpu-workers"]
	if !ok {
		return
	}
	pool.taints = append(pool.taints, fakeTaint{Key: "node.kubernetes.io/not-ready", Effect: "NoExecute"})
	pools["cpu-workers"] = pool
}

// writePoolMetadataTargets renders a pending change: `{}` and `[]` mean none.
func writePoolMetadataTargets(out map[string]any, pending poolMetadataSent) {
	if pending.labels != nil {
		labels := make(map[string]any, len(*pending.labels))
		for key, value := range *pending.labels {
			labels[key] = value
		}
		out["targetLabels"] = labels
	}
	if pending.taints != nil {
		out["targetTaints"] = taintBodies(*pending.taints)
	}
}

// settlePoolMetadata ends a `nodePools` change. A failed one leaves every pool
// with its current sets and the cluster active, as the contract says.
func (c *cluster) settlePoolMetadata(o *objects) error {
	if nameCarries(c.displayName, poolMetadataFails) {
		return c.undoPoolMetadata("failed", "INVALID_CONFIGURATION",
			"The cluster's template can't take the node pool change. The pools keep their current labels and taints.")
	}
	return c.commitPoolMetadata(o)
}

// commitPoolMetadata completes a `nodePools` change, a cancel that came too
// late included: each pool takes its pending sets and shows no target.
func (c *cluster) commitPoolMetadata(o *objects) error {
	for id, change := range c.metadataTargets {
		c.poolMetadata[id] = change.over(c.poolMetadata[id])
	}
	c.metadataTargets = nil
	return c.complete(o)
}

// undoPoolMetadata ends a failed or cancelled `nodePools` change: every pool
// keeps its current sets. The cluster returns to active, unless the previous
// sets can't be confirmed back in place or a cancel came before the change
// ran, which settle it failed.
func (c *cluster) undoPoolMetadata(status, reason, message string) error {
	c.metadataTargets = nil
	var err error
	switch {
	case nameCarries(c.displayName, poolMetadataRollbackUnconfirmed):
		c.state, c.stateReason = "failed", "INTERNAL"
		c.stateMessage = "The node pools' previous labels and taints could not be confirmed back in place."
		err = c.finish(status)
	case status == "cancelled" && nameCarries(c.displayName, poolMetadataCancelEarly):
		c.state, c.stateReason = "failed", "CANCELLED"
		c.stateMessage = "The node pool change was cancelled before it began to run."
		err = c.finish(status)
	default:
		c.stateReason, c.stateMessage = reason, message
		err = c.finish(status)
		c.state = "active"
	}
	if status == "cancelled" {
		c.op.reason = "CANCELLED"
	}
	return err
}
