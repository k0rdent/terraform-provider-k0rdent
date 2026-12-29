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
	reservation   string
	id, uid       string
	owner         instanceOwner
	pool          string
	poolUID       string
	member        int // 1-based, across the owner's pools in name order
	slot          int // allocation order within the pool
	mac, guid     string
	ethernet, ibA string
	deleted       bool // the record of an instance whose owner was deleted
	degraded      bool
	powerError    string
	hostState     string // set while nothing runs on the host
}

type instanceOwner struct {
	id, uid     string
	cluster     bool
	displayName *string
	kept        string
	poolSlots   map[string]poolAllocation
	hosts       map[string]string
}

func (c *cluster) instanceOwner() instanceOwner {
	return instanceOwner{id: c.id, uid: c.uid, cluster: true, displayName: c.displayName, poolSlots: c.poolSlots}
}

func (g *instanceGroup) instanceOwner() instanceOwner {
	return instanceOwner{id: g.id, uid: g.uid, displayName: g.displayName, kept: g.kept, poolSlots: g.poolSlots, hosts: g.hosts}
}

func (owner instanceOwner) slug() string {
	if owner.cluster {
		return "cluster-" + owner.id
	}
	return owner.id
}

func (owner instanceOwner) poolUID(where scope, pool string) string {
	kind := "instance-group-node-pool"
	if owner.cluster {
		kind = "cluster-node-pool"
	}
	return uidFor(where, kind, owner.uid+"/"+pool)
}

func (o *objects) instancesOf(g *instanceGroup) []fakeInstance {
	instances := instancesFor(o, g.instanceOwner(), g.held)
	for i := range instances {
		instances[i].reservation = g.reservation(o.scope, instances[i].pool)
	}
	return instances
}

func instancesFor[N int | int32](o *objects, owner instanceOwner, pools map[string]N) []fakeInstance {
	octet := len(owner.id)%200 + 10
	var out []fakeInstance
	member := 0
	for _, pool := range sortedMapKeys(pools) {
		poolUID := owner.poolUID(o.scope, pool)
		for i := range int(pools[pool]) {
			member++
			slot := poolSlot(owner.poolSlots[pool], i)
			uid := uidFor(o.scope, "instance", fmt.Sprintf("%s/%s/%d", owner.uid, pool, slot))
			hostUID := uidFor(o.scope, "instance", fmt.Sprintf("%s/%s/%d", owner.slug(), pool, slot))
			tail := hostUID[len(hostUID)-12:]
			out = append(out, fakeInstance{
				id:       "inst-" + strings.ReplaceAll(uid, "-", ""),
				uid:      uid,
				owner:    owner,
				pool:     pool,
				poolUID:  poolUID,
				member:   member,
				slot:     slot,
				mac:      "02:" + tail[2:4] + ":" + tail[4:6] + ":" + tail[6:8] + ":" + tail[8:10] + ":" + tail[10:12],
				guid:     "0x0002c903" + tail[4:12],
				ethernet: fmt.Sprintf("10.80.%d.%d", octet, member),
				ibA:      fmt.Sprintf("10.81.%d.%d", octet, member),
				degraded: pool == owner.kept,
			})
			last := &out[len(out)-1]
			last.hostState = owner.hosts[last.id]
			if _, sent := o.power[last.id]; sent && owner.displayName != nil && strings.Contains(*owner.displayName, powerFails) {
				last.powerError = powerFailure
			}
		}
	}
	return out
}

type poolAllocation struct {
	survivors []int
	next      int // first slot that has never been allocated
}

func poolSlot(allocation poolAllocation, index int) int {
	if index < len(allocation.survivors) {
		return allocation.survivors[index]
	}
	return allocation.next + index - len(allocation.survivors)
}

func (o *objects) release(instances []fakeInstance) {
	for _, in := range instances {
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
	for _, c := range clusterKind.under(o, "") {
		out = append(out, c.instances(o)...)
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
	case in.hostState != "":
		return in.hostState
	case in.degraded:
		return "degraded"
	}
	return instanceState
}

func (in fakeInstance) serverSlug() string {
	return fmt.Sprintf("srv-%s-%s-%d", in.owner.slug(), in.pool, in.member)
}

func (in fakeInstance) body(region, project string) map[string]any {
	slug := in.serverSlug()
	out := map[string]any{
		"id":           in.id,
		"uid":          in.uid,
		"nodePool":     in.pool,
		"nodePoolUuid": in.poolUID,
		"serverSlug":   slug,
		"state":        in.state(),
		"createdAt":    fixedTime,
		"selfLink":     projectPath(region, project) + "/compute/instances/" + in.id,
		"inventory":    map[string]any{},
	}
	if in.reservation != "" {
		out["reservationUuid"] = in.reservation
	}
	if in.owner.cluster {
		out["clusterId"], out["clusterUuid"] = in.owner.id, in.owner.uid
	} else {
		out["instanceGroupId"], out["instanceGroupUuid"] = in.owner.id, in.owner.uid
	}
	if in.deleted {
		out["deletedAt"] = fixedTime
		out["health"] = map[string]any{"state": "unknown"}
		out["networkConfiguration"] = []any{}
		return out
	}
	out["hostname"] = slug
	out["health"] = map[string]any{"state": "healthy", "reason": nil, "observedAt": fixedTime, "expiresAt": fixedEpoch.Add(time.Hour).Format(time.RFC3339)}
	out["inventory"] = in.inventory()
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

// inventory is what a host's hardware report holds on a server with a network
// adapter of each kind.
func (in fakeInstance) inventory() map[string]any {
	return map[string]any{
		"cpu":             map[string]any{"vendor": "Example", "model": "Example CPU", "sockets": 2},
		"gpu":             map[string]any{"vendor": "Example", "family": "Example", "model": "Example GPU", "count": 4, "vramGiB": 96},
		"ram":             map[string]any{"totalGiB": 512},
		"internalStorage": map[string]any{"bootDeviceSizeGiB": 480, "nvmeDeviceSizeGiB": 3840, "nvmeDevices": 4},
		"nics":            map[string]any{"ethernet": 1, "infiniband": 1},
		"pciDevicesLayout": []any{
			map[string]any{
				"slot": "0000:01:00.0", "device_category": "ethernet", "vendor": "Example", "device": "Example DPU",
				"mac_address": in.mac, "is_dpu": true, "is_primary_dpu": true,
			},
			map[string]any{
				"slot": "0000:02:00.0", "device_category": "infiniband", "vendor": "Example", "device": "Example HCA",
				"description": "InfiniBand adapter", "guid": in.guid, "numa_node": 0, "path": "/devices/pci0000:00/0000:02:00.0",
			},
		},
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	filter := instanceListFilter{
		reservation: strings.ToLower(q.Get("reservationUuid")),
		cluster:     q.Get("clusterId"), clusterUID: strings.ToLower(q.Get("clusterUuid")),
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
	reservation                    string
	group, groupUID, pool, poolUID string
	cluster, clusterUID            string
	states, ids, serverSlugs       []string
}

func (f instanceListFilter) matches(in fakeInstance) bool {
	return (f.reservation == "" || f.reservation == in.reservation) && f.matchesOwner(in.owner) &&
		(f.pool == "" || in.pool == f.pool) && (f.poolUID == "" || in.poolUID == f.poolUID) &&
		matchesInstanceValue(f.states, in.state()) && matchesInstanceValue(f.ids, in.id) &&
		(len(f.serverSlugs) == 0 || slices.Contains(f.serverSlugs, in.serverSlug()))
}

func (f instanceListFilter) matchesOwner(owner instanceOwner) bool {
	if owner.cluster {
		return f.group == "" && f.groupUID == "" && (f.cluster == "" || f.cluster == owner.id) && (f.clusterUID == "" || f.clusterUID == owner.uid)
	}
	return f.cluster == "" && f.clusterUID == "" && (f.group == "" || f.group == owner.id) && (f.groupUID == "" || f.groupUID == owner.uid)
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
	in, ok := s.in(r).findInstance(w, id)
	if !ok {
		return
	}
	if in.deleted && !showDeleted {
		instanceGone(w, id)
		return
	}
	writeJSON(w, http.StatusOK, in.body(region, project))
}

func (o *objects) findInstance(w http.ResponseWriter, id string) (fakeInstance, bool) {
	for _, in := range o.allInstances(true) {
		if in.id == id {
			return in, true
		}
	}
	apiError(w, http.StatusNotFound, "NOT_FOUND", "not found: instance \""+id+"\"")
	return fakeInstance{}, false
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
	found, ok := o.findInstance(w, id)
	if !ok {
		return
	}
	if found.deleted {
		instanceGone(w, id)
		return
	}
	if found.owner.displayName != nil && strings.Contains(*found.owner.displayName, powerUnsupported) {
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
