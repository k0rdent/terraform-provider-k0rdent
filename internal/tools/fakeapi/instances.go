package main

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type fakeInstance struct {
	id, uid       string
	group         *instanceGroup
	pool          string
	member        int // 1-based, across the group's pools in name order
	mac, guid     string
	ethernet, ibA string
	deleted       bool // the record of an instance whose group was deleted
	degraded      bool
	powerError    string
}

func (o *objects) instancesOf(g *instanceGroup) []fakeInstance {
	pools := make([]string, 0, len(g.held))
	for p := range g.held {
		pools = append(pools, p)
	}
	sort.Strings(pools)

	octet := len(g.id)%200 + 10
	var out []fakeInstance
	member := 0
	for _, pool := range pools {
		for i := range int(g.held[pool]) {
			member++
			uid := uidFor(o.scope, "instance", fmt.Sprintf("%s/%s/%d", g.id, pool, i))
			tail := uid[len(uid)-12:]
			out = append(out, fakeInstance{
				id:       "inst-" + strings.ReplaceAll(uid, "-", ""),
				uid:      uid,
				group:    g,
				pool:     pool,
				member:   member,
				mac:      "02:" + tail[2:4] + ":" + tail[4:6] + ":" + tail[6:8] + ":" + tail[8:10] + ":" + tail[10:12],
				guid:     "0x0002c903" + tail[4:12],
				ethernet: fmt.Sprintf("10.80.%d.%d", octet, member),
				ibA:      fmt.Sprintf("10.81.%d.%d", octet, member),
				degraded: pool == g.kept,
			})
			last := &out[len(out)-1]
			if _, sent := o.power[last.id]; sent && g.displayName != nil && strings.Contains(*g.displayName, powerFails) {
				last.powerError = powerFailure
			}
		}
	}
	return out
}

func (o *objects) release(g *instanceGroup) {
	for _, in := range o.instancesOf(g) {
		delete(o.power, in.id)
		in.powerError = ""
		in.uid = uidFor(o.scope, "instance", fmt.Sprintf("%s/record-%d", in.uid, len(o.released)))
		in.id = "inst-" + strings.ReplaceAll(in.uid, "-", "")
		in.deleted, in.degraded = true, false
		o.released = append(o.released, in)
	}
}

func (o *objects) allInstances(deleted ...bool) []fakeInstance {
	var out []fakeInstance
	for _, g := range instanceGroupKind.under(o, "") {
		out = append(out, o.instancesOf(g)...)
	}
	if len(deleted) > 0 && deleted[0] {
		out = append(out, o.released...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

const instanceState = "running"

const provisionFailedPartWay = "provisioning of the host failed part-way; deprovision the instance to release what the host still holds"

func (in fakeInstance) state() string {
	switch {
	case in.deleted:
		return "deleted"
	case in.degraded:
		return "degraded"
	}
	return instanceState
}

func (in fakeInstance) body(region, project string) map[string]any {
	slug := fmt.Sprintf("srv-%s-%s-%d", in.group.id, in.pool, in.member)
	out := map[string]any{
		"id":                in.id,
		"uid":               in.uid,
		"instanceGroupId":   in.group.id,
		"instanceGroupUuid": in.group.uid,
		"nodePool":          in.pool,
		"serverSlug":        slug,
		"hostname":          slug,
		"state":             in.state(),
		"health":            map[string]any{"state": "healthy"},
		"createdAt":         fixedTime,
		"selfLink":          projectPath(region, project) + "/compute/instances/" + in.id,
		"inventory":         map[string]any{},
		"networkConfiguration": []any{
			map[string]any{"type": "ethernet", "macAddress": in.mac, "ipAddresses": []any{in.ethernet}},
			map[string]any{"type": "infiniband", "guid": in.guid, "ipAddresses": []any{in.ibA}},
		},
	}
	if in.degraded {
		out["stateMessage"] = provisionFailedPartWay
		out["networkConfiguration"] = []any{
			map[string]any{"type": "ethernet", "macAddress": in.mac, "ipAddresses": []any{}},
			map[string]any{"type": "infiniband", "guid": in.guid, "ipAddresses": []any{}},
		}
	}
	if in.deleted {
		out["deletedAt"] = fixedTime
	}
	if in.powerError != "" {
		out["lastPowerActionError"] = in.powerError
	}
	return out
}

func (s *state) listInstances(w http.ResponseWriter, r *http.Request) {
	region, project := r.PathValue("region"), r.PathValue("project")
	q := r.URL.Query()

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	group, pool := q.Get("instanceGroupId"), q.Get("nodePool")
	states := q["inStates"]
	showDeleted := q.Get("showDeleted") == "true" || slices.Contains(states, "deleted")
	var matched []fakeInstance
	for _, in := range o.allInstances(showDeleted) {
		if group != "" && in.group.id != group {
			continue
		}
		if pool != "" && in.pool != pool {
			continue
		}
		if len(states) > 0 && !slices.Contains(states, in.state()) {
			continue
		}
		matched = append(matched, in)
	}

	items := make([]any, 0, len(matched))
	for _, in := range matched {
		items = append(items, in.body(region, project))
	}
	instanceList.serve(w, r, items)
}

func (s *state) getInstance(w http.ResponseWriter, r *http.Request) {
	region, project, id := r.PathValue("region"), r.PathValue("project"), r.PathValue("id")

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.in(r).allInstances(true) {
		if in.id != id {
			continue
		}
		if in.deleted && r.URL.Query().Get("showDeleted") != "true" {
			instanceGone(w, id)
			return
		}
		writeJSON(w, http.StatusOK, in.body(region, project))
		return
	}
	apiError(w, http.StatusNotFound, "NOT_FOUND", "not found: instance \""+id+"\"")
}

func instanceGone(w http.ResponseWriter, id string) {
	apiError(w, http.StatusGone, "GONE", "instance \""+id+"\" was deleted")
}

func narrowedAddresses(instances []fakeInstance, n fakeConsumerNetwork) ([]string, bool) {
	var out []string
	for _, in := range instances {
		switch {
		case in.degraded:
			// Not checked on API v1.3.1, and it has no address to give.
		case n.Type == "ethernet" && n.MacAddress != nil && strings.EqualFold(*n.MacAddress, in.mac):
			out = append(out, in.ethernet)
		case n.Type == "infiniband" && n.GUID != nil && strings.EqualFold(*n.GUID, in.guid):
			out = append(out, in.ibA)
		}
	}
	return out, len(out) > 0
}

const (
	powerGuard       = 10 * time.Minute
	powerFails       = "fake-power-fails"
	powerUnsupported = "fake-power-unsupported"
)

const powerFailure = "the machine's power controller refused the action"

var powerActions = []string{"powerOn", "powerOff", "powerCycle", "gracefulShutdown", "gracefulRestart", "forceRestart"}

type powered struct {
	action string
	at     time.Time
}

func (s *state) executeInstancePowerAction(w http.ResponseWriter, r *http.Request) {
	region, project, id, verb := r.PathValue("region"), r.PathValue("project"), r.PathValue("id"), r.PathValue("action")
	if !slices.Contains(powerActions, verb) {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "action must be one of "+strings.Join(powerActions, ", "))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	var found *fakeInstance
	for _, in := range o.allInstances(true) {
		if in.id == id {
			found = &in
			break
		}
	}
	if found == nil {
		apiError(w, http.StatusNotFound, "NOT_FOUND", "not found: instance \""+id+"\"")
		return
	}
	if found.deleted {
		instanceGone(w, id)
		return
	}
	if found.group.displayName != nil && strings.Contains(*found.group.displayName, powerUnsupported) {
		errorEnvelope(w, http.StatusConflict, "", "this instance's server has no power control",
			[]any{map[string]any{"reason": "POWER_ACTION_UNSUPPORTED"}})
		return
	}
	now := time.Now()
	if last, ok := o.power[id]; ok && now.Sub(last.at) < powerGuard {
		wait := int((powerGuard - now.Sub(last.at)).Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		errorEnvelope(w, http.StatusConflict, "", "a power action was already accepted for this instance's server",
			[]any{map[string]any{"reason": "POWER_ACTION_IN_FLIGHT", "metadata": map[string]any{"retryAfterSeconds": wait}}})
		return
	}
	o.power[id] = powered{action: verb, at: now}
	writeJSON(w, http.StatusAccepted, found.body(region, project))
}
