package fake

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// groupHolding puts a provisioned group in the scope listAll addresses.
func groupHolding(s *state, id string, held map[string]int32) *instanceGroup {
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	g := &instanceGroup{id: id, uid: o.newUID("instance_group", id), state: "active",
		pools: held, held: held}
	o.groups[at{id: id}] = g
	return g
}

// Instances are derived from what each group holds, page one at a time on the
// cursor, and refuse a page larger than the contract's 200.
func TestInstancesComeFromWhatEachGroupHolds(t *testing.T) {
	s := newState()
	groupHolding(s, "trainers", map[string]int32{"gpu": 2, "cpu": 1})
	groupHolding(s, "loaders", map[string]int32{"cpu": 1})

	rec := httptest.NewRecorder()
	s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?pageSize=500", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("pageSize 500 answered %d, want the contract's 422", rec.Code)
	}

	var ids []string
	token := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("the list never ended")
		}
		pageIDs, next := trainersInstancesPage(t, s, token)
		ids = append(ids, pageIDs...)
		if next == "" {
			break
		}
		token = next
	}
	if len(ids) != 3 {
		t.Errorf("trainers holds %v, want its three hosts", ids)
	}
}

// A grant narrowed to one MAC address grants that host's address and nothing
// else, and one naming no interface in the group is refused, as the contract
// says.
func TestANarrowedGrantMatchesOneInterface(t *testing.T) {
	s := newState()
	g := groupHolding(s, "trainers", map[string]int32{"gpu": 2})
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	hosts := o.instancesOf(g)

	mac := hosts[1].mac
	got, ok := narrowedAddresses(hosts, fakeConsumerNetwork{Type: "ethernet", MacAddress: &mac})
	if !ok || len(got) != 1 || got[0] != hosts[1].ethernet {
		t.Errorf("narrowed to %s: got %v, want [%s]", mac, got, hosts[1].ethernet)
	}

	guid := hosts[0].guid
	got, ok = narrowedAddresses(hosts, fakeConsumerNetwork{Type: "infiniband", GUID: &guid})
	if !ok || len(got) != 1 || got[0] != hosts[0].ibA {
		t.Errorf("narrowed to %s: got %v, want [%s]", guid, got, hosts[0].ibA)
	}

	other := "02:00:00:00:00:00"
	if _, ok := narrowedAddresses(hosts, fakeConsumerNetwork{Type: "ethernet", MacAddress: &other}); ok {
		t.Error("a MAC address on no member matched")
	}
}

// instanceStates lists every page of the scope's instances for one query and
// returns their states, sorted.
func instanceStates(t *testing.T, s *state, query string) []string {
	t.Helper()
	var got []string
	token := ""
	for pages := 0; ; pages++ {
		if pages > 20 {
			t.Fatal("the list never ended")
		}
		rec := httptest.NewRecorder()
		s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?pageSize=200&pageToken="+token+query, nil))
		var out struct {
			Instances     []struct{ State string } `json:"instances"`
			NextPageToken string                   `json:"nextPageToken"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v", rec.Body, err)
		}
		for _, in := range out.Instances {
			got = append(got, in.State)
		}
		if out.NextPageToken == "" {
			break
		}
		token = out.NextPageToken
	}
	sort.Strings(got)
	return got
}

// `inStates` keeps the hosts in any state it names. Every host here is
// running, so naming only another state answers none, and naming running
// among others answers all of them.
func TestInstancesNarrowToTheStatesAskedFor(t *testing.T) {
	s := newState()
	groupHolding(s, "trainers", map[string]int32{"gpu": 1, "cpu": 1})

	if got := fmt.Sprint(instanceStates(t, s, "")); got != "[running running]" {
		t.Fatalf("the group's hosts read as %s, want two running", got)
	}
	if got := instanceStates(t, s, "&inStates=stopped"); len(got) != 0 {
		t.Errorf("inStates=stopped answered %v, want none", got)
	}
	if got := fmt.Sprint(instanceStates(t, s, "&inStates=stopped&inStates=running")); got != "[running running]" {
		t.Errorf("stopped or running answered %s, want both hosts", got)
	}
}

func TestInstanceListRejectsInvalidQueries(t *testing.T) {
	s := newState()
	groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	for _, query := range []string{
		"showDeleted=maybe", "showDeleted=", "inStates=healthy", "inStates=",
		"instanceGroupUuid=oops", "nodePoolUuid=oops", "clusterUuid=oops", "reservationUuid=oops",
		"instanceId=", "instanceId=bogus", "serverSlug=", "pageSize=", "pageToken=unknown",
	} {
		t.Run(query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?"+query, nil))
			assertInvalidInstanceQuery(t, rec)
		})
	}
}

func TestInstanceListIntersectsIdentityFilters(t *testing.T) {
	s := newState()
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	group := groupHolding(s, "trainers", map[string]int32{"gpu": 3})
	hosts := o.instancesOf(group)
	for _, test := range []struct {
		name string
		q    url.Values
		want []string
	}{
		{"either ID", url.Values{"instanceId": {hosts[0].id, hosts[2].id}}, []string{hosts[0].id, hosts[2].id}},
		{"ID and one of two slugs", url.Values{
			"instanceId": {hosts[0].id, hosts[1].id}, "serverSlug": {hosts[0].serverSlug(), hosts[2].serverSlug()},
		}, []string{hosts[0].id}},
		{"another owner", url.Values{"instanceGroupId": {group.id}, "clusterId": {"other"}}, nil},
		{"another reservation", url.Values{"reservationUuid": {"00000000-0000-0000-0000-000000000001"}}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.q.Set("limit", "10")
			rec := httptest.NewRecorder()
			s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?"+test.q.Encode(), nil))
			var page struct{ Instances []struct{ ID string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("instance list returned %d %s, %v", rec.Code, rec.Body, err)
			}
			var got []string
			for _, row := range page.Instances {
				got = append(got, row.ID)
			}
			slices.Sort(test.want)
			if !slices.Equal(got, test.want) {
				t.Errorf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestInstanceGetRejectsInvalidDeletionMode(t *testing.T) {
	s := newState()
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	group := groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	id := o.instancesOf(group)[0].id
	r := httptest.NewRequest(http.MethodGet, "/?showDeleted=maybe", nil)
	r.SetPathValue("id", id)
	rec := httptest.NewRecorder()
	s.getInstance(rec, r)
	assertInvalidInstanceQuery(t, rec)
}

func assertInvalidInstanceQuery(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnprocessableEntity ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`"details":[{"reason":"INVALID_ARGUMENT"`)) {
		t.Fatalf("invalid instance query returned %d %s", rec.Code, rec.Body)
	}
}

// An instance whose group was deleted is kept as a deleted record, which
// only `showDeleted=true` or `inStates=deleted` returns. The contract turns
// `showDeleted` on for `inStates=deleted`, so that alone finds it. A group
// of the same id made again has live instances beside the records.
func TestADeletedGroupLeavesDeletedRecords(t *testing.T) {
	s := newState()
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	old := groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	instanceGroupKind.drop(o, at{id: old.id}, old)
	groupHolding(s, "trainers", map[string]int32{"gpu": 1})

	for query, want := range map[string]string{
		"":                                   "[running]",
		"&showDeleted=true":                  "[deleted running]",
		"&inStates=deleted":                  "[deleted]",
		"&inStates=running":                  "[running]",
		"&inStates=deleted&inStates=running": "[deleted running]",
	} {
		if got := fmt.Sprint(instanceStates(t, s, query+"&instanceGroupId=trainers")); got != want {
			t.Errorf("%q answered %s, want %s", query, got, want)
		}
	}
}

// power sends one power action to an instance in the scope groupHolding uses.
func power(s *state, id, verb string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("id", id)
	r.SetPathValue("action", verb)
	rec := httptest.NewRecorder()
	s.executeInstancePowerAction(rec, r)
	return rec
}

// A power action is accepted once and answers the instance as it was, a
// second inside the guard interval is refused with the wait, and a host that
// can't be powered, or isn't there, is refused for that.
func TestAPowerActionIsAcceptedOnceAndGuarded(t *testing.T) {
	s := newState()
	g := groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	id := o.instancesOf(g)[0].id

	if rec := power(s, id, "explode"); rec.Code != http.StatusBadRequest {
		t.Errorf("an action outside the vocabulary answered %d, want 400", rec.Code)
	}
	rec := power(s, id, "powerCycle")
	var accepted struct {
		ID    string  `json:"id"`
		State string  `json:"state"`
		Error *string `json:"lastPowerActionError"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil || rec.Code != http.StatusAccepted ||
		accepted.ID != id || accepted.State != "running" || accepted.Error != nil {
		t.Fatalf("first action: %d %s", rec.Code, rec.Body)
	}

	rec = power(s, id, "powerOff")
	var refused struct {
		Error struct {
			Details []struct {
				Reason   string         `json:"reason"`
				Metadata map[string]any `json:"metadata"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &refused); err != nil || rec.Code != http.StatusConflict ||
		len(refused.Error.Details) != 1 || refused.Error.Details[0].Reason != "POWER_ACTION_IN_FLIGHT" ||
		refused.Error.Details[0].Metadata["retryAfterSeconds"] == nil || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second action: %d %s, Retry-After %q", rec.Code, rec.Body, rec.Header().Get("Retry-After"))
	}

	if rec := power(s, "inst-00000000000000000000000000000000", "powerOn"); rec.Code != http.StatusNotFound {
		t.Errorf("an instance that isn't there answered %d, want 404", rec.Code)
	}
	name := "x " + powerUnsupported
	g.displayName = &name
	if rec := power(s, id, "powerOn"); rec.Code != http.StatusConflict ||
		!bytes.Contains(rec.Body.Bytes(), []byte("POWER_ACTION_UNSUPPORTED")) {
		t.Errorf("a host with no power control: %d %s", rec.Code, rec.Body)
	}
}

// A host whose group carries powerFails reports lastPowerActionError once an
// action has been accepted for it, and not before, not even in the 202.
func TestAFailedPowerActionShowsOnTheInstance(t *testing.T) {
	s := newState()
	g := groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	name := "x " + powerFails
	g.displayName = &name
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	id := o.instancesOf(g)[0].id
	if got := o.instancesOf(g)[0].powerError; got != "" {
		t.Fatalf("a failure before any action: %q", got)
	}
	if rec := power(s, id, "powerOff"); rec.Code != http.StatusAccepted ||
		bytes.Contains(rec.Body.Bytes(), []byte("lastPowerActionError")) {
		t.Fatalf("the 202 is the instance at submission, with no failure yet: %d %s", rec.Code, rec.Body)
	}
	if got := o.instancesOf(g)[0].body("r", "p")["lastPowerActionError"]; got != powerFailure {
		t.Errorf("after the action the instance reports %v, want %q", got, powerFailure)
	}
}

// A deleted instance's record answers 410, not 404, to a power action and to
// a read, as the service does, and a read with showDeleted returns it.
func TestADeletedInstanceIsGone(t *testing.T) {
	s := newState()
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	old := groupHolding(s, "trainers", map[string]int32{"gpu": 1})
	live := o.instancesOf(old)[0]
	instanceGroupKind.drop(o, at{id: old.id}, old)
	replacement := groupHolding(s, old.id, map[string]int32{"gpu": 1})
	if got := o.instancesOf(replacement)[0]; got.id == live.id || got.uid == live.uid {
		t.Errorf("the replacement reused the released instance identity: %s, %s", got.id, got.uid)
	}
	id := live.id

	if rec := power(s, id, "powerOn"); rec.Code != http.StatusGone ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`"GONE"`)) {
		t.Errorf("a power action on a deleted instance: %d %s", rec.Code, rec.Body)
	}
	for query, want := range map[string]int{"": http.StatusGone, "?showDeleted=true": http.StatusOK} {
		r := httptest.NewRequest(http.MethodGet, "/"+query, nil)
		r.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		s.getInstance(rec, r)
		if rec.Code != want {
			t.Errorf("reading a deleted instance with %q answered %d, want %d: %s", query, rec.Code, want, rec.Body)
			continue
		}
		if want == http.StatusOK {
			var record map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			for field, value := range map[string]string{
				"id": strconv.Quote(live.id), "uid": strconv.Quote(live.uid),
				"nodePoolUuid": strconv.Quote(live.poolUID), "state": `"deleted"`,
				"serverSlug": `"srv-trainers-gpu-1"`, "deletedAt": strconv.Quote(fixedTime),
				"networkConfiguration": `[]`, "health": `{"state":"unknown"}`, "inventory": `{}`,
			} {
				if got := string(record[field]); got != value {
					t.Errorf("deleted instance %s = %s, want %s", field, got, value)
				}
			}
			if _, present := record["hostname"]; present {
				t.Errorf("deleted instance still published a hostname: %s", record["hostname"])
			}
		}
	}
}

// readGroup reads instance group g in r/p.
func readGroup(t *testing.T, s *state) map[string]any {
	t.Helper()
	code, out := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "g"}, "")
	if code != http.StatusOK {
		t.Fatalf("read the group: %d %v", code, out)
	}
	return out
}

// poolsOf is a group read's node pools by name.
func poolsOf(t *testing.T, out map[string]any) map[string]map[string]any {
	t.Helper()
	pools := map[string]map[string]any{}
	for _, p := range listOf(t, out["nodePools"]) {
		pool := object(t, p)
		pools[fmt.Sprint(pool["nodePool"])] = pool
	}
	return pools
}

// failedFiredGroup creates group g of two pools whose create fails after the
// first pool's hosts started provisioning, and reads it until it settles,
// returning every read.
func failedFiredGroup(t *testing.T, s *state) []map[string]any {
	t.Helper()
	if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil,
		`{"id":"g","clusterType":"/v1/regions/r/compute/cluster-types/gpu-training","displayName":"`+createFailsFired+`",`+
			`"nodePools":[{"nodePool":"control-plane","size":1},{"nodePool":"gpu-workers","size":2}]}`); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	var reads []map[string]any
	for range 6 * settleAfter {
		out := readGroup(t, s)
		reads = append(reads, out)
		if out["state"] != "creating" {
			return reads
		}
	}
	t.Fatal("the group never settled")
	return nil
}

// API v1.3.1: a create that fails after one pool's hosts started provisioning
// gives back each pool that never did, `releasing` and then `released`, while
// the group is still `creating`, and then reports `failed`, naming the kept
// pool and the released ones. The kept pool holds its hosts.
func TestAFailedCreateGivesBackThePoolsThatNeverStartedProvisioning(t *testing.T) {
	s := newState()
	reads := failedFiredGroup(t, s)
	checkUnstartedPoolRelease(t, reads[:len(reads)-1])
	final := reads[len(reads)-1]
	const want = "provisioning failed; node pool(s) control-plane were kept because their hosts had started " +
		"provisioning; delete the group to remove them; node pool(s) gpu-workers were released"
	if final["state"] != "failed" || final["statusReason"] != want || final["stateMessage"] != want {
		t.Fatalf("settled: %v", final)
	}
	pools := poolsOf(t, final)
	if pools["control-plane"]["notReadyCount"] != float64(1) || pools["gpu-workers"]["readyCount"] != nil ||
		pools["control-plane"]["reservationPhase"] != nil || pools["gpu-workers"]["reservationPhase"] != nil {
		t.Errorf("settled pools: %v", pools)
	}
}

// The kept pool's host failed provisioning part-way, so its instance reads
// `degraded`, with the API v1.3.1 stateMessage, until the group is deleted.
func TestAHostThatFailedProvisioningPartWayReadsDegraded(t *testing.T) {
	s := newState()
	failedFiredGroup(t, s)
	got := listFailedGroupHosts(t, s, "")
	if len(got) != 1 || got[0]["state"] != "degraded" || got[0]["stateMessage"] != provisionFailedPartWay {
		t.Fatalf("the failed group's hosts read %v, want one degraded", got)
	}
	networks := listOf(t, got[0]["networkConfiguration"])
	if len(networks) != 2 {
		t.Fatalf("degraded host has %d interfaces, want Ethernet and InfiniBand", len(networks))
	}
	selectors := map[string]string{"ethernet": "macAddress", "infiniband": "guid"}
	for _, raw := range networks {
		network := object(t, raw)
		kind, typed := network["type"].(string)
		field := selectors[kind]
		selector, hasSelector := network[field].(string)
		if !typed || field == "" || !hasSelector || selector == "" {
			t.Errorf("degraded interface lacks an expected hardware selector: %v", network)
		}
		delete(selectors, kind)
		if addresses := listOf(t, network["ipAddresses"]); len(addresses) != 0 {
			t.Errorf("degraded interface %v has addresses %v, want none", network, addresses)
		}
	}
	if code, out := in(t, s.deleteInstanceGroup, http.MethodDelete, "r", "p", map[string]string{"id": "g"}, ""); code != http.StatusNoContent {
		t.Fatalf("delete: %d %v", code, out)
	}
	for range 4 * settleAfter {
		if code, _ := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", map[string]string{"id": "g"}, ""); code == http.StatusNotFound {
			break
		}
	}
	if got := listFailedGroupHosts(t, s, "showDeleted=true"); len(got) != 1 || got[0]["state"] != "deleted" {
		t.Errorf("after the delete the hosts read %v", got)
	}
}

func listFailedGroupHosts(t *testing.T, s *state, query string) []map[string]any {
	t.Helper()
	code, out := in(t, s.listInstances, http.MethodGet, "r", "p", nil, "")
	if query != "" {
		req := httptest.NewRequest(http.MethodGet, "/?"+query, nil)
		req.SetPathValue("region", "r")
		req.SetPathValue("project", "p")
		rec := httptest.NewRecorder()
		s.listInstances(rec, req)
		code = rec.Code
		out = nil
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	if code != http.StatusOK {
		t.Fatalf("list: %d %v", code, out)
	}
	var got []map[string]any
	for _, in := range listOf(t, out["instances"]) {
		got = append(got, object(t, in))
	}
	return got
}

func TestAnInfiniBandGroupGrantKeepsInfiniBandAddressesAfterScale(t *testing.T) {
	s := newState()
	if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, groupSized(2)); code != http.StatusCreated {
		t.Fatalf("group: %d %v", code, out)
	}
	for range settleAfter {
		readGroup(t, s)
	}
	o := s.scopes[scope{"r", "p"}]
	hosts := o.instancesOf(o.groups[at{id: "g"}])
	consumer := `"consumers":[{"type":"instanceGroup","ref":"g","network":{"type":"infiniband"}}]`
	if code, out := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10,`+consumer+`}`); code != http.StatusCreated {
		t.Fatalf("store: %d %v", code, out)
	}
	grant := func() map[string]any {
		t.Helper()
		_, out := call(t, s.getFileStore, http.MethodGet, "fs", "")
		return object(t, listOf(t, out["consumerStatus"])[0])
	}
	requireGrant := func(want []string) {
		t.Helper()
		got := grant()
		addresses := listOf(t, got["resolvedAddresses"])
		if got["state"] != "active" || len(addresses) != len(want) {
			t.Fatalf("grant = %v, want active addresses %v", got, want)
		}
		for i := range want {
			if addresses[i] != want[i] {
				t.Errorf("resolved addresses = %v, want InfiniBand addresses %v", addresses, want)
				return
			}
		}
	}
	for range 2 * settleAfter {
		grant()
	}
	requireGrant([]string{hosts[0].ibA, hosts[1].ibA})

	checkScaledGroupGrant(t, s, grant)
	hosts = o.instancesOf(o.groups[at{id: "g"}])
	requireGrant([]string{hosts[0].ibA, hosts[1].ibA, hosts[2].ibA})
}

// API v1.3.1 grants a group only the addresses its running members have. A
// member being provisioned or `degraded` has none to give,
// so a group of only those is refused with group_no_ready_hosts, a grant
// stays on the old members through a scale and takes the new ones once they
// run, and while no member gives an address the stored set is kept.
func TestAGroupGrantTakesOnlyTheAddressesMembersHave(t *testing.T) {
	s := newState()
	failedFiredGroup(t, s)
	consumer := `"consumers":[{"type":"instanceGroup","ref":"g","network":{"type":"ethernet"}}]`
	code, out := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10,`+consumer+`}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(errorMessage(out), "group_no_ready_hosts") {
		t.Fatalf("a grant to a group of degraded hosts: %d %v", code, out)
	}

	host := listFailedGroupHosts(t, s, "")[0]
	network := object(t, listOf(t, host["networkConfiguration"])[0])
	mac, ok := network["macAddress"].(string)
	if !ok {
		t.Fatalf("MAC address has type %T, want string", network["macAddress"])
	}
	narrowedConsumer := fmt.Sprintf(`"consumers":[{"type":"instanceGroup","ref":"g","network":{"type":"ethernet","macAddress":%q}}]`, mac)
	code, out = in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10,`+narrowedConsumer+`}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(errorMessage(out), "group_no_ready_hosts") ||
		strings.Contains(errorMessage(out), "matches no interface") {
		t.Fatalf("a narrowed grant to a degraded host: %d %v", code, out)
	}

	s = newState()
	if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, groupSized(2)); code != http.StatusCreated {
		t.Fatalf("group: %d %v", code, out)
	}
	for range settleAfter {
		readGroup(t, s)
	}
	g := s.scopes[scope{"r", "p"}].groups[at{id: "g"}]
	if code, out := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
		`{"id":"fs","shareType":"general","capacityGiB":10,`+consumer+`}`); code != http.StatusCreated {
		t.Fatalf("store: %d %v", code, out)
	}
	grant := func() map[string]any {
		t.Helper()
		_, out := call(t, s.getFileStore, http.MethodGet, "fs", "")
		return object(t, listOf(t, out["consumerStatus"])[0])
	}
	for range 2 * settleAfter {
		grant()
	}
	if got := grant(); got["state"] != "active" || len(listOf(t, got["resolvedAddresses"])) != 2 {
		t.Fatalf("granted: %v", got)
	}
	checkScaledGroupGrant(t, s, grant)

	g.kept = "workers"
	got := grant()
	if got["state"] != "failed" || got["stateReason"] != "GROUP_NO_READY_HOSTS" || len(listOf(t, got["resolvedAddresses"])) != 3 {
		t.Errorf("with no member addressed, the grant reads %v, want its stored three kept", got)
	}
}

func TestAGroupGrantUsesTheSelectedFabric(t *testing.T) {
	for _, tc := range []struct {
		fabric, initial, scaled string
	}{
		{fabric: "ethernet", initial: "[10.80.11.1 10.80.11.2]", scaled: "[10.80.11.1 10.80.11.2 10.80.11.3]"},
		{fabric: "infiniband", initial: "[10.81.11.1 10.81.11.2]", scaled: "[10.81.11.1 10.81.11.2 10.81.11.3]"},
	} {
		t.Run(tc.fabric, func(t *testing.T) {
			s := newState()
			if code, out := in(t, s.createInstanceGroup, http.MethodPost, "r", "p", nil, groupSized(2)); code != http.StatusCreated {
				t.Fatalf("group: %d %v", code, out)
			}
			for range settleAfter {
				readGroup(t, s)
			}
			consumer := fmt.Sprintf(`"consumers":[{"type":"instanceGroup","ref":"g","network":{"type":%q}}]`, tc.fabric)
			if code, out := in(t, s.createFileStore, http.MethodPost, "r", "p", nil,
				`{"id":"fs","shareType":"general","capacityGiB":10,`+consumer+`}`); code != http.StatusCreated {
				t.Fatalf("store: %d %v", code, out)
			}
			grant := func() map[string]any {
				t.Helper()
				_, out := call(t, s.getFileStore, http.MethodGet, "fs", "")
				return object(t, listOf(t, out["consumerStatus"])[0])
			}
			for range 2 * settleAfter {
				grant()
			}
			if got := grant(); got["state"] != "active" || fmt.Sprint(got["resolvedAddresses"]) != tc.initial {
				t.Fatalf("initial grant = %v, want addresses %s", got, tc.initial)
			}
			if code, out := in(t, s.scaleInstanceGroup, http.MethodPost, "r", "p", map[string]string{"id": "g"},
				`{"nodePools":[{"nodePool":"workers","size":3}]}`); code != http.StatusOK {
				t.Fatalf("scale: %d %v", code, out)
			}
			for range settleAfter {
				readGroup(t, s)
			}
			for range 4 * settleAfter {
				grant()
			}
			if got := grant(); got["state"] != "active" || fmt.Sprint(got["resolvedAddresses"]) != tc.scaled {
				t.Fatalf("refreshed grant = %v, want addresses %s", got, tc.scaled)
			}
		})
	}
}

// The instance list pages by offset as the contract documents it: the page
// asked for, the filtered `totalCount`, and a 422 for a `limit` past 200, for
// a value out of range, or for a request that mixes in the cursor.
func TestInstancesPageByOffset(t *testing.T) {
	s := newState()
	groupHolding(s, "trainers", map[string]int32{"gpu": 2, "cpu": 1})
	groupHolding(s, "loaders", map[string]int32{"cpu": 1})

	seen := map[string]bool{}
	for offset := 0; offset < 4; offset += 3 {
		code, out := readInstancesOffsetPage(t, s, fmt.Sprintf("offset=%d&limit=3", offset))
		if code != http.StatusOK || out.TotalCount == nil || *out.TotalCount != 4 ||
			*out.Offset != offset || *out.Limit != 3 || out.Next != "" {
			t.Fatalf("offset %d: %d %+v, want a page at %d of limit 3, totalCount 4 and no token", offset, code, out, offset)
		}
		wantLength := 3
		if offset == 3 {
			wantLength = 1
		}
		if len(out.Instances) != wantLength {
			t.Errorf("offset %d page length=%d, want %d", offset, len(out.Instances), wantLength)
		}
		page := map[string]bool{}
		for _, in := range out.Instances {
			if page[in.ID] {
				t.Errorf("instance %s occurs twice on offset page %d", in.ID, offset)
			}
			if seen[in.ID] {
				t.Errorf("instance %s occurs on both pages", in.ID)
			}
			page[in.ID], seen[in.ID] = true, true
		}
	}
	if len(seen) != 4 {
		t.Errorf("two offset pages of 3 held %d distinct instances, want all 4", len(seen))
	}
	if _, out := readInstancesOffsetPage(t, s, "offset=0&limit=200&instanceGroupId=trainers"); len(out.Instances) != 3 || *out.TotalCount != 3 {
		t.Errorf("a filtered page: %d rows, totalCount %v, want 3 and 3", len(out.Instances), out.TotalCount)
	}
	for _, query := range []string{"limit=201", "limit=0", "offset=-1", "includeTotal=maybe", "offset=0&pageSize=2", "limit=2&pageToken=x"} {
		if code, _ := readInstancesOffsetPage(t, s, query); code != http.StatusUnprocessableEntity {
			t.Errorf("?%s answered %d, want the contract's 422", query, code)
		}
	}
}

func trainersInstancesPage(t *testing.T, s *state, token string) (ids []string, next string) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?pageSize=200&instanceGroupId=trainers&pageToken="+token, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct {
		Instances []struct {
			ID                   string `json:"id"`
			InstanceGroupID      string `json:"instanceGroupId"`
			NetworkConfiguration []struct {
				Type, MacAddress, GUID string
			} `json:"networkConfiguration"`
		} `json:"instances"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, in := range out.Instances {
		if in.InstanceGroupID != "trainers" || len(in.NetworkConfiguration) != 2 {
			t.Errorf("instance %s: group %q, %d interfaces", in.ID, in.InstanceGroupID, len(in.NetworkConfiguration))
		}
		ids = append(ids, in.ID)
	}
	return ids, out.NextPageToken
}

func checkUnstartedPoolRelease(t *testing.T, reads []map[string]any) {
	t.Helper()
	var phases []string
	for i, out := range reads {
		pools := poolsOf(t, out)
		if i == 0 {
			// Both pools take hosts until the first one fails.
			for _, pool := range []string{"control-plane", "gpu-workers"} {
				if phase := pools[pool]["reservationPhase"]; phase != "acquiring" {
					t.Errorf("before the failure, pool %s read phase %v", pool, phase)
				}
			}
			continue
		}
		if phase, ok := pools["control-plane"]["reservationPhase"]; ok {
			t.Errorf("the kept pool read phase %v", phase)
		}
		if phase, ok := pools["gpu-workers"]["reservationPhase"]; ok {
			if out["statusReason"] != rollbackInFlight || out["stateMessage"] != rollbackInFlight {
				t.Errorf("rolling back, the group says %v", out["statusReason"])
			}
			if len(phases) == 0 || phases[len(phases)-1] != phase {
				phases = append(phases, fmt.Sprint(phase))
			}
		}
	}
	if fmt.Sprint(phases) != "[releasing released]" {
		t.Errorf("the unfired pool read phases %v, want releasing then released", phases)
	}
}

func checkScaledGroupGrant(t *testing.T, s *state, grant func() map[string]any) {
	t.Helper()
	if code, out := in(t, s.scaleInstanceGroup, http.MethodPost, "r", "p", map[string]string{"id": "g"},
		`{"nodePools":[{"nodePool":"workers","size":3}]}`); code != http.StatusOK {
		t.Fatalf("scale: %d %v", code, out)
	}
	if got := grant(); got["state"] != "active" || len(listOf(t, got["resolvedAddresses"])) != 2 {
		t.Errorf("while the new host provisions, the grant reads %v", got)
	}
	for range settleAfter {
		readGroup(t, s)
	}
	for range 4 * settleAfter {
		grant()
	}
	if got := grant(); got["state"] != "active" || len(listOf(t, got["resolvedAddresses"])) != 3 {
		t.Errorf("once the host runs, the grant reads %v", got)
	}

}

type instancesOffsetPage struct {
	Instances  []struct{ ID string } `json:"instances"`
	TotalCount *int                  `json:"totalCount"`
	Offset     *int                  `json:"offset"`
	Limit      *int                  `json:"limit"`
	Next       string                `json:"nextPageToken"`
}

func readInstancesOffsetPage(t *testing.T, s *state, query string) (int, instancesOffsetPage) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?"+query, nil))
	var out instancesOffsetPage
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: %v", rec.Body, err)
		}
	}
	return rec.Code, out
}

// A group pool only grows in place. A size at or below the count the pool
// holds is refused and changes nothing, so a shrink has to replace the group.
// The PoolScale model relies on this (formal/PoolScale.tla, Shrinks).
func TestAGroupPoolIsNeverShrunkOrResizedInPlace(t *testing.T) {
	for _, size := range []string{"1", "2"} {
		t.Run(size, func(t *testing.T) {
			s := newState()
			activeGroup(t, s, "g")
			id := map[string]string{"id": "x"}
			code, out := in(t, s.scaleInstanceGroup, http.MethodPost, "r", "p", id,
				`{"nodePools":[{"nodePool":"workers","size":`+size+`}]}`)
			if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out), "must exceed the settled count") {
				t.Fatalf("scale to %s: %d %v, want 422 naming the settled count", size, code, out)
			}
			_, got := in(t, s.getInstanceGroup, http.MethodGet, "r", "p", id, "")
			pools := listOf(t, got["nodePools"])
			if got["state"] != "active" {
				t.Fatalf("after the refused scale: state %v, pools %v, want active", got["state"], pools)
			}
			var workers map[string]any
			for _, row := range pools {
				if pool := object(t, row); pool["nodePool"] == "workers" {
					workers = pool
				}
			}
			if workers == nil || workers["desiredCount"] != float64(2) || workers["readyCount"] != float64(2) {
				t.Errorf("after the refused scale: pool %v, want workers desiredCount=2 and readyCount=2", workers)
			}
		})
	}
}

func TestClusterInstancesAfterIDReuse(t *testing.T) {
	s := newState()
	o := s.in(httptest.NewRequest(http.MethodGet, "/", nil))
	groupHolding(s, "training", map[string]int32{"workers": 1})
	create := func() *cluster {
		c := &cluster{id: "training", uid: o.newUID("cluster", "training"), state: "active", pools: map[string]int{"workers": 2, "system": 1}}
		clusterKind.put(o, "", c.id, c)
		return c
	}
	old := create()
	clusterKind.drop(o, at{id: old.id}, old)
	current := create()
	for _, tc := range []struct {
		name, query string
		owner       *cluster
		count       int
	}{
		{"old live", "clusterUuid=" + old.uid, old, 0},
		{"old deleted", "clusterUuid=" + old.uid + "&inStates=deleted", old, 2},
		{"replacement", "clusterUuid=" + current.uid + "&showDeleted=true", current, 2},
		{"different owners", "clusterUuid=" + current.uid + "&instanceGroupId=training", current, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			s.listInstances(rec, httptest.NewRequest(http.MethodGet, "/?limit=10&nodePool=workers&"+tc.query, nil))
			var page struct {
				Instances []struct{ ClusterID, ClusterUUID, NodePool, NodePoolUUID, InstanceGroupID string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != http.StatusOK || len(page.Instances) != tc.count {
				t.Fatalf("expected %d hosts, got %d %s, %v", tc.count, rec.Code, rec.Body, err)
			}
			for _, row := range page.Instances {
				wantPool := uidFor(o.scope, "cluster-node-pool", tc.owner.uid+"/workers")
				if row.ClusterID != "training" || row.ClusterUUID != tc.owner.uid || row.InstanceGroupID != "" || row.NodePool != "workers" || row.NodePoolUUID != wantPool {
					t.Errorf("wrong owner or pool: %+v", row)
				}
			}
		})
	}
}
