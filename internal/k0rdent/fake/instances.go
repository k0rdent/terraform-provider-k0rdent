package fake

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type fakeInstance struct {
	id, uid       string
	group         *instanceGroup
	pool          string
	poolUID       string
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
		poolUID := g.poolUID(o.scope, pool)
		for i := range int(g.held[pool]) {
			member++
			uid := uidFor(o.scope, "instance", fmt.Sprintf("%s/%s/%d", g.uid, pool, i))
			hostUID := uidFor(o.scope, "instance", fmt.Sprintf("%s/%s/%d", g.id, pool, i))
			tail := hostUID[len(hostUID)-12:]
			out = append(out, fakeInstance{
				id:       "inst-" + strings.ReplaceAll(uid, "-", ""),
				uid:      uid,
				group:    g,
				pool:     pool,
				poolUID:  poolUID,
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

func (in fakeInstance) serverSlug() string {
	return fmt.Sprintf("srv-%s-%s-%d", in.group.id, in.pool, in.member)
}

func (in fakeInstance) body(region, project string) map[string]any {
	slug := in.serverSlug()
	out := map[string]any{
		"id":                in.id,
		"uid":               in.uid,
		"instanceGroupId":   in.group.id,
		"instanceGroupUuid": in.group.uid,
		"nodePool":          in.pool,
		"nodePoolUuid":      in.poolUID,
		"serverSlug":        slug,
		"state":             in.state(),
		"createdAt":         fixedTime,
		"selfLink":          projectPath(region, project) + "/compute/instances/" + in.id,
		"inventory":         map[string]any{},
	}
	if in.deleted {
		out["deletedAt"] = fixedTime
		out["health"] = map[string]any{"state": "unknown"}
		out["networkConfiguration"] = []any{}
		return out
	}
	out["hostname"] = slug
	out["health"] = map[string]any{"state": "healthy"}
	out["networkConfiguration"] = []any{
		map[string]any{"type": "ethernet", "macAddress": in.mac, "ipAddresses": []any{in.ethernet}},
		map[string]any{"type": "infiniband", "guid": in.guid, "ipAddresses": []any{in.ibA}},
	}
	if in.degraded {
		out["stateMessage"] = provisionFailedPartWay
		out["networkConfiguration"] = []any{
			map[string]any{"type": "ethernet", "macAddress": in.mac, "ipAddresses": []any{}},
			map[string]any{"type": "infiniband", "guid": in.guid, "ipAddresses": []any{}},
		}
	}
	if in.powerError != "" {
		out["lastPowerActionError"] = in.powerError
	}
	return out
}

func (s *state) listInstances(w http.ResponseWriter, r *http.Request) {
	region, project := r.PathValue("region"), r.PathValue("project")
	q := r.URL.Query()
	showDeleted, ok := readInstanceDeletionMode(w, q)
	if !ok {
		return
	}
	if problem := instanceFilterProblem(q); problem != "" {
		invalidInstanceQuery(w, problem)
		return
	}
	if q.Get("clusterId") != "" || q.Has("clusterUuid") || q.Has("reservationUuid") {
		instanceList.serve(w, r, nil)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	filter := instanceListFilter{
		group: q.Get("instanceGroupId"), groupUID: strings.ToLower(q.Get("instanceGroupUuid")),
		pool: q.Get("nodePool"), poolUID: strings.ToLower(q.Get("nodePoolUuid")),
		states: q["inStates"], ids: q["instanceId"], serverSlugs: q["serverSlug"],
	}
	var items []any
	for _, in := range o.allInstances(showDeleted || slices.Contains(filter.states, "deleted")) {
		if filter.matches(in) {
			items = append(items, in.body(region, project))
		}
	}
	instanceList.serve(w, r, items)
}

type instanceListFilter struct {
	group, groupUID, pool, poolUID string
	states, ids, serverSlugs       []string
}

func (f instanceListFilter) matches(in fakeInstance) bool {
	return (f.group == "" || in.group.id == f.group) &&
		(f.groupUID == "" || in.group.uid == f.groupUID) &&
		(f.pool == "" || in.pool == f.pool) && (f.poolUID == "" || in.poolUID == f.poolUID) &&
		matchesInstanceValue(f.states, in.state()) && matchesInstanceValue(f.ids, in.id) &&
		(len(f.serverSlugs) == 0 || slices.Contains(f.serverSlugs, in.serverSlug()))
}

func matchesInstanceValue(values []string, value string) bool {
	return len(values) == 0 || slices.Contains(values, value)
}

var instanceIDPattern = regexp.MustCompile(`^inst-[0-9a-f]{32}$`)

func instanceFilterProblem(q url.Values) string {
	for _, key := range []string{"instanceGroupUuid", "nodePoolUuid", "clusterUuid", "reservationUuid"} {
		if q.Has(key) && (len(q.Get(key)) != 36 || uuid.Validate(q.Get(key)) != nil) {
			return key + " must be a UUID"
		}
	}
	for _, state := range q["inStates"] {
		if !k0rdent.ListInstancesParamsInStates(state).Valid() {
			return "inStates must contain only instance states"
		}
	}
	for _, id := range q["instanceId"] {
		if !instanceIDPattern.MatchString(id) {
			return "instanceId must be an instance ID"
		}
	}
	for _, slug := range q["serverSlug"] {
		if strings.TrimSpace(slug) == "" {
			return "serverSlug must not be blank"
		}
	}
	return ""
}

func readInstanceDeletionMode(w http.ResponseWriter, q url.Values) (showDeleted, ok bool) {
	switch {
	case !q.Has("showDeleted"), q.Get("showDeleted") == "false":
		return false, true
	case q.Get("showDeleted") == "true":
		return true, true
	default:
		invalidInstanceQuery(w, "showDeleted must be a boolean")
		return false, false
	}
}

func invalidInstanceQuery(w http.ResponseWriter, message string) {
	errorEnvelope(w, http.StatusUnprocessableEntity, "", message, []any{map[string]any{"reason": "INVALID_ARGUMENT"}})
}

func (s *state) getInstance(w http.ResponseWriter, r *http.Request) {
	region, project, id := r.PathValue("region"), r.PathValue("project"), r.PathValue("id")
	showDeleted, ok := readInstanceDeletionMode(w, r.URL.Query())
	if !ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.in(r).allInstances(true) {
		if in.id != id {
			continue
		}
		if in.deleted && !showDeleted {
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
	matched := false
	for _, in := range instances {
		switch {
		case n.Type == "ethernet" && n.MacAddress != nil && strings.EqualFold(*n.MacAddress, in.mac):
			matched = true
			if !in.degraded {
				out = append(out, in.ethernet)
			}
		case n.Type == "infiniband" && n.GUID != nil && strings.EqualFold(*n.GUID, in.guid):
			matched = true
			if !in.degraded {
				out = append(out, in.ibA)
			}
		}
	}
	return out, matched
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
