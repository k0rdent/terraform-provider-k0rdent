package fake

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
)

type fakeNetwork struct {
	id          string
	uid         string
	kind        string // evpn, infiniband, nvlink
	displayName *string
	description *string
	tags        map[string]string

	serviceType string
	mtu         *int
	dhcpEnabled *bool
	dnsServers  *[]string
	vlanID      string // as written, "auto" included

	partition string
	pkey      string
	index0    *bool
	ipOverIB  *bool

	clusterID          string // non-empty when the cluster lifecycle owns this, not the tenant
	vpc, schemaEntryID string
	state              string
	reads              int
}

type fakeSubnet struct {
	id            string
	uid           string
	network       string
	addressPool   string
	prefixLength  int
	gateway       string
	cidr          string
	excludeRanges []string
	displayName   *string
	description   *string
	tags          map[string]string
	clusterID     string // as on fakeNetwork
	schemaEntryID string // as on fakeNetwork
	state         string
	reads         int
}

type fakeVPC struct {
	id             string
	uid            string
	owner          string
	ownerKind      string
	ownerUID       string
	backend        string // "nico" carries security groups; "ufo" answers 409
	securityGroups []string
	defaultGroup   string
	state          string
	reads          int
	render         fabricRender
}

const vpcsSegment = "/networking/vpcs/"

func (o *objects) networkPath(id string) string {
	return projectPath(o.scope.region, o.scope.project) + "/networking/networks/" + id
}

func (o *objects) instanceGroupVPC(version fakeVersion, id, uid string) {
	if version.vpcs != nil && len(version.vpcs) == 0 {
		return
	}
	o.vpcForOwner("instance_group", id, uid)
}

func (o *objects) vpcForOwner(ownerKind, ownerID, ownerUID string) {
	withNetworks := !strings.Contains(ownerID, noSubnetsMarker)
	vpc := o.nextVPCName(ownerKind, ownerID, withNetworks)
	backend := "nico"
	if strings.Contains(ownerID, ufoBackendMarker) {
		backend = "ufo"
	}
	v := &fakeVPC{
		id: vpc, uid: o.newUID("vpc", vpc), backend: backend,
		owner: ownerID, ownerKind: ownerKind, ownerUID: ownerUID,
		securityGroups: []string{}, state: "active",
	}
	o.vpcs[at{id: vpc}] = v

	var prefixes []string
	if withNetworks {
		network, subnet := vpc+"-net", vpc+"-net-sub"
		o.networks[at{id: network}] = &fakeNetwork{
			id: network, uid: o.newUID("network", network),
			kind: "evpn", serviceType: "l2vpn", vlanID: "4002",
			clusterID: ownerID, vpc: ufoCRName(vpc), schemaEntryID: "cluster-net",
			state: "active", displayName: ptr("cluster network"),
		}
		o.subnets[at{network, subnet}] = &fakeSubnet{
			id: subnet, uid: o.newUID("subnet", network+"/"+subnet), network: network,
			addressPool: "pool-routable", prefixLength: 24,
			cidr: "10.90.0.0/24", clusterID: ownerID, schemaEntryID: "cluster-subnet", state: "active",
			displayName: ptr("cluster subnet"),
		}
		prefixes = append(prefixes, "10.90.0.0/24")
	}

	if backend != "nico" {
		return
	}
	g := defaultGroup(v, prefixes)
	if g == nil {
		return
	}
	g.uid = o.newUID("security group", g.id)
	o.groupsSec[at{id: g.id}] = g
	v.defaultGroup = g.id
	v.securityGroups = []string{g.id}
}

func (o *objects) nextVPCName(kind, id string, withNetworks bool) string {
	const maxVPCName = 63
	budget := maxVPCName
	if withNetworks {
		budget -= len("-net-sub")
	}
	id = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, strings.ToLower(id))
	take := func(prefix, suffix string) string {
		return strings.TrimRight(prefix[:min(len(prefix), budget-len(suffix))], "-") + suffix
	}
	free := func(candidate string) bool {
		network := candidate + "-net"
		return o.vpcs[at{id: candidate}] == nil &&
			(!withNetworks || o.networks[at{id: network}] == nil && o.subnets[at{network, network + "-sub"}] == nil)
	}
	if primary := take("vpc-"+id, ""); free(primary) {
		return primary
	}
	fallback := "vpc-" + strings.ReplaceAll(kind, "_", "-") + "-" + id
	if candidate := take(fallback, ""); free(candidate) {
		return candidate
	}
	for i := 2; ; i++ {
		if candidate := take(fallback, "-"+strconv.Itoa(i)); free(candidate) {
			return candidate
		}
	}
}

const maxDefaultGroupPrefixes = 16

func defaultGroup(v *fakeVPC, prefixes []string) *fakeSecurityGroup {
	const suffix = "-default"
	random := make([]byte, 4)
	// Random as upstream, so no provider or test can derive the id.
	_, _ = rand.Read(random)
	slug := v.id
	if budget := 63 - len(suffix) - 8 - 1; len(slug) > budget {
		slug = slug[:budget]
	}
	slug = strings.TrimRight(slug, "-")

	sorted := slices.Compact(slices.Sorted(slices.Values(prefixes)))
	if len(sorted) == 0 || len(sorted) > maxDefaultGroupPrefixes {
		return nil
	}
	ingress := make([]fakeRule, 0, len(sorted)*len(sorted))
	for _, src := range sorted {
		for _, dst := range sorted {
			ingress = append(ingress, fakeRule{
				Name: ptr(fmt.Sprintf("intra-vpc-%d", len(ingress))), Protocol: "any", Action: "permit",
				SourcePrefix: src, DestinationPrefix: dst,
			})
		}
	}
	egress := make([]fakeRule, 0, len(sorted))
	for _, dst := range sorted {
		egress = append(egress, fakeRule{
			Name: ptr(fmt.Sprintf("intra-vpc-egress-%d", len(egress))), Protocol: "any", Action: "permit",
			SourcePrefix: "0.0.0.0/0", DestinationPrefix: dst,
		})
	}

	return &fakeSecurityGroup{
		id:          slug + "-" + hex.EncodeToString(random) + suffix,
		ownerKind:   "vpc",
		ownerID:     v.uid,
		state:       "active",
		displayName: ptr("Default (" + v.id + ")"),
		description: ptr("Platform-managed default security group for VPC " + v.id +
			". Permits traffic between the VPC's subnet prefixes, in both directions, " +
			"and nothing else. Not editable and cannot be deleted. To add rules, such " +
			"as egress leaving the VPC, attach your own group to the cluster or " +
			"instance group, or list it next to this group on the VPC: a VPC list " +
			"without this group replaces it."),
		ingress: ingress,
		egress:  egress,
	}
}

func (o *objects) dropOwner(ownerKind, ownerID, ownerUID string) {
	for key, vpc := range o.vpcs {
		if vpc.ownerKind == ownerKind && vpc.owner == ownerID && vpc.ownerUID == ownerUID {
			o.dropOwnerNetwork(key.id)
			o.dropVPC(key.id)
		}
	}
}

func (o *objects) dropVPC(id string) {
	if v, ok := o.vpcs[at{id: id}]; ok && v.defaultGroup != "" {
		delete(o.groupsSec, at{id: v.defaultGroup})
	}
	delete(o.vpcs, at{id: id})
}

func (o *objects) dropOwnerNetwork(vpc string) {
	network := vpc + "-net"
	n, ok := o.networks[at{id: network}]
	if !ok || n.clusterID == "" {
		return
	}
	for k, sub := range o.subnets {
		if k.parent == network && sub.clusterID != "" {
			delete(o.subnets, k)
		}
	}
	if len(subnetKind.under(o, network)) == 0 {
		delete(o.networks, at{id: network})
	}
}

func refusePlatformWrite(w http.ResponseWriter, clusterID, message string) bool {
	if clusterID == "" {
		return false
	}
	recordedConflict(w, "immutable field: "+message, "CONFLICT_IMMUTABLE")
	return true
}

func ptr[T any](v T) *T { return &v }

func nilIfEmpty(p *string) *string {
	if orZero(p) == "" {
		return nil
	}
	return p
}

func orZero[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

func (s *state) listNetworks(w http.ResponseWriter, r *http.Request) {
	vpc := r.URL.Query().Get("vpc")
	serveObjects(s, w, r, networkKind, networkList, networkJSON, func(n *fakeNetwork) bool {
		return vpc == "" || n.vpc == vpc
	})
}

func (s *state) createNetwork(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          *string            `json:"id"`
		Type        string             `json:"type"`
		DisplayName *string            `json:"displayName"`
		Description *string            `json:"description"`
		Tags        *map[string]string `json:"tags"`
		MTU         *int               `json:"mtu"`
		DhcpEnabled *bool              `json:"dhcpEnabled"`
		DNSServers  *[]string          `json:"dnsServers"`
		Evpn        *struct {
			Type string `json:"type"`
		} `json:"evpn"`
		Vlan *struct {
			ID *string `json:"id"`
		} `json:"vlan"`
		Infiniband *struct {
			Partition *string `json:"partition"`
			Pkey      *string `json:"pkey"`
			Index0    *bool   `json:"index0"`
			IPOverIB  *bool   `json:"ipOverIb"`
		} `json:"infiniband"`
		Nvlink *struct {
			Partition *string `json:"partition"`
		} `json:"nvlink"`
	}
	if !decode(w, r, &body) {
		return
	}

	switch body.Type {
	case "evpn", "infiniband", "nvlink":
	default:
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"type must be evpn, infiniband or nvlink, got "+body.Type)
		return
	}
	if body.Type == "evpn" && orZero(body.Evpn).Type == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "evpn.type is required on an evpn network")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, _, ok := networkKind.admit(s, w, r)
	if !ok {
		return
	}
	id, ok := networkKind.claim(s, w, o, "", body.ID)
	if !ok {
		return
	}

	n := &fakeNetwork{
		id: id, uid: o.newUID("network", id), kind: body.Type,
		displayName: body.DisplayName, description: body.Description,
		mtu: body.MTU, dhcpEnabled: body.DhcpEnabled, dnsServers: body.DNSServers,
		tags: orZero(body.Tags), state: "creating",
	}

	switch body.Type {
	case "evpn":
		n.serviceType = body.Evpn.Type
		n.vlanID = "auto"
		if vlan := orZero(body.Vlan).ID; vlan != nil {
			n.vlanID = *vlan
		}
	case "infiniband":
		ib := orZero(body.Infiniband)
		n.partition, n.pkey = orZero(ib.Partition), orZero(ib.Pkey)
		n.index0, n.ipOverIB = ib.Index0, ib.IPOverIB
	case "nvlink":
		n.partition = orZero(orZero(body.Nvlink).Partition)
	}

	networkKind.put(o, "", id, n)
	writeJSON(w, http.StatusCreated, networkJSON(o, n))
}

func (s *state) getNetwork(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, networkKind, networkJSON)
}

func (s *state) updateNetwork(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DisplayName *string            `json:"displayName"`
		Description *string            `json:"description"`
		Tags        *map[string]string `json:"tags"`
	}
	if !decode(w, r, &body) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	n, _, ok := networkKind.find(w, r, o)
	if !ok || refusePlatformWrite(w, n.clusterID,
		fmt.Sprintf("network %q is provisioned by a cluster and cannot be modified", n.id)) {
		return
	}
	n.displayName = patchString(n.displayName, body.DisplayName)
	n.description = patchString(n.description, body.Description)
	if body.Tags != nil {
		n.tags = *body.Tags
		if len(n.tags) == 0 {
			n.tags = nil
		}
	}
	writeJSON(w, http.StatusOK, networkJSON(o, n))
}

func (s *state) deleteNetwork(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	n, where, ok := networkKind.find(w, r, o)
	if !ok || refusePlatformWrite(w, n.clusterID,
		fmt.Sprintf("network %q is provisioned by a cluster and cannot be deleted", n.id)) ||
		!networkKind.admitDelete(w, where, n) {
		return
	}
	if held := subnetKind.under(o, n.id); len(held) > 0 {
		apiError(w, http.StatusConflict, "CONFLICT",
			"the network still holds subnet "+held[0].id)
		return
	}
	networkKind.tearDown(o, where, n)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listSubnets(w http.ResponseWriter, r *http.Request) {
	serveObjects(s, w, r, subnetKind, subnetList, subnetJSON, nil)
}

func (s *state) createSubnet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID              *string            `json:"id"`
		AddressPool     *string            `json:"addressPool"`
		PrefixLength    int                `json:"prefixLength"`
		AllocateGateway *bool              `json:"allocateGateway"`
		ExcludeRanges   *[]string          `json:"excludeRanges"`
		DisplayName     *string            `json:"displayName"`
		Description     *string            `json:"description"`
		Tags            *map[string]string `json:"tags"`
	}
	if !decode(w, r, &body) {
		return
	}
	region := r.PathValue("region")
	pool, prefix, ok := subnetAddressPool(w, region, body.AddressPool, body.PrefixLength)
	if !ok {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, network, ok := subnetKind.admit(s, w, r)
	if !ok {
		return
	}
	if n := o.networks[at{id: network}]; n != nil && refusePlatformWrite(w, n.clusterID,
		fmt.Sprintf("network %q is cluster-provisioned and does not accept tenant subnets", network)) {
		return
	}
	id, ok := subnetKind.claim(s, w, o, network, body.ID)
	if !ok {
		return
	}

	s.subnetSeq++
	sub := &fakeSubnet{
		id: id, uid: o.newUID("subnet", network+"/"+id), network: network, addressPool: *body.AddressPool,
		prefixLength: body.PrefixLength,
		displayName:  body.DisplayName, description: body.Description,
		tags:  orZero(body.Tags),
		state: "creating",
	}
	if body.ExcludeRanges != nil {
		sub.excludeRanges = asRanges(*body.ExcludeRanges)
	}
	cidr, last := allocateInPool(prefix, s.subnetSeq, body.PrefixLength)
	sub.cidr = cidr
	if body.AllocateGateway != nil && *body.AllocateGateway && pool["routable"] == true {
		sub.gateway = last
	}
	subnetKind.put(o, network, id, sub)

	writeJSON(w, http.StatusCreated, subnetJSON(o, sub))
}

func subnetAddressPool(w http.ResponseWriter, region string, addressPool *string, prefixLength int) (map[string]any, string, bool) {
	if addressPool == nil {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "addressPool is required")
		return nil, "", false
	}
	ref, ok := addresspool.ParseSubnetCreateReference(*addressPool)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "addressPool must be a regional address pool URI")
		return nil, "", false
	}
	if ref.Region != region {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "addressPool must resolve in this region")
		return nil, "", false
	}
	pool, ok := findAddressPool(ref.ID)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"addressPool does not resolve in this region: "+*addressPool)
		return nil, "", false
	}
	minLen, minOK := pool["minPrefixLength"].(int)
	maxLen, maxOK := pool["maxPrefixLength"].(int)
	prefixes, prefixesOK := pool["prefixes"].([]string)
	if !minOK || !maxOK || !prefixesOK || len(prefixes) == 0 {
		apiError(w, http.StatusInternalServerError, "INTERNAL",
			fmt.Sprintf("the fake's pool %v has no integer prefix bounds or no prefix", pool["id"]))
		return nil, "", false
	}
	if prefixLength < minLen || prefixLength > maxLen {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("prefixLength %d is outside pool %v's range of %d to %d",
				prefixLength, pool["id"], minLen, maxLen))
		return nil, "", false
	}
	return pool, prefixes[0], true
}

func (s *state) getSubnet(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, subnetKind, subnetJSON)
}

func (s *state) deleteSubnet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	sub, where, ok := subnetKind.find(w, r, o)
	if !ok || refusePlatformWrite(w, sub.clusterID,
		fmt.Sprintf("subnet %q is cluster-provisioned and cannot be deleted by tenants", sub.id)) ||
		!subnetKind.admitDelete(w, where, sub) {
		return
	}
	subnetKind.tearDown(o, where, sub)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listVPCs(w http.ResponseWriter, r *http.Request) {
	// The owner filters match the owner's uid, not its id.
	query := r.URL.Query()
	cluster := query.Get("clusterId")
	group := query.Get("instanceGroupId")
	owner := query.Get("owner")
	ownerKind := query.Get("ownerKind")
	ownerID := query.Get("ownerId")
	if (cluster != "" || group != "") && s.consumeEmptyOwnedVPCList() {
		vpcList.serve(w, r, []any{})
		return
	}
	serveObjects(s, w, r, vpcKind, vpcList, vpcJSON, func(v *fakeVPC) bool {
		return (cluster == "" || (v.ownerKind == "cluster" && v.ownerUID == cluster)) &&
			(group == "" || (v.ownerKind == "instance_group" && v.ownerUID == group)) &&
			(owner == "" || v.ownerKind == owner) &&
			(ownerKind == "" || v.ownerKind == ownerKind) &&
			(ownerID == "" || v.ownerUID == ownerID)
	})
}

func (s *state) consumeEmptyOwnedVPCList() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	empty := s.emptyOwnedVPCLists > 0
	if empty {
		s.emptyOwnedVPCLists--
	}
	return empty
}

func (s *state) getVPC(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, vpcKind, vpcJSON)
}

func networkTags(tags map[string]string) map[string]string {
	if tags == nil {
		return map[string]string{}
	}
	return tags
}

func networkObjectJSON(id, uid, state, selfLink string) map[string]any {
	return map[string]any{
		"id":        id,
		"uid":       uid,
		"state":     state,
		"selfLink":  selfLink,
		"createdAt": fixedTime,
		"updatedAt": fixedTime,
	}
}

func networkJSON(o *objects, n *fakeNetwork) map[string]any {
	subnets := []any{}
	for _, sub := range subnetKind.under(o, n.id) {
		subnets = append(subnets, subnetJSON(o, sub))
	}
	out := networkObjectJSON(n.id, n.uid, n.state, o.networkPath(n.id))
	out["type"] = n.kind
	out["subnets"] = subnets
	// Populated on purpose: a provider that folds it into tags plans its removal.
	out["systemTags"] = map[string]string{"managed-by": "fakeapi"}
	failureDetail(n.state, out)
	if n.clusterID != "" {
		out["clusterId"] = n.clusterID
		out["vpc"] = n.vpc
		out["schemaEntryId"] = n.schemaEntryID
	}
	out["displayName"] = orZero(n.displayName)
	out["description"] = orZero(n.description)
	out["tags"] = networkTags(n.tags)

	switch n.kind {
	case "evpn":
		out["evpn"] = map[string]any{"type": n.serviceType}
		out["vlan"] = map[string]any{"id": n.vlanID}
		setPresent(out, "mtu", n.mtu)
		setPresent(out, "dhcpEnabled", n.dhcpEnabled)
		setPresent(out, "dnsServers", n.dnsServers)
	case "infiniband":
		ib := map[string]any{}
		if n.pkey != "" {
			ib["pkey"] = n.pkey
		}
		if n.partition != "" {
			ib["partition"] = n.partition
		}
		setPresent(ib, "index0", n.index0)
		setPresent(ib, "ipOverIb", n.ipOverIB)
		out["infiniband"] = ib
	case "nvlink":
		if n.partition != "" {
			out["nvlink"] = map[string]any{"partition": n.partition}
		}
	}
	return out
}

func subnetJSON(o *objects, sub *fakeSubnet) map[string]any {
	network := o.networkPath(sub.network)
	out := networkObjectJSON(sub.id, sub.uid, sub.state, network+"/subnets/"+sub.id)
	out["addressPool"] = sub.addressPool
	out["prefixLength"] = sub.prefixLength
	out["network"] = network
	failureDetail(sub.state, out)
	if sub.clusterID != "" {
		out["clusterId"] = sub.clusterID
		out["schemaEntryId"] = sub.schemaEntryID
	}
	if sub.state == "active" {
		out["ipVersion"] = "IPV4"
		out["cidr"] = sub.cidr
		if sub.gateway != "" {
			out["gateway"] = sub.gateway
		}
	}
	out["excludeRanges"] = []string{}
	if sub.excludeRanges != nil {
		out["excludeRanges"] = sub.excludeRanges
	}
	out["displayName"] = orZero(sub.displayName)
	out["description"] = orZero(sub.description)
	out["tags"] = networkTags(sub.tags)
	out["systemTags"] = map[string]string{}
	return out
}

func asRanges(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch p, err := netip.ParsePrefix(item); {
		case err == nil:
			p = p.Masked()
			last := p.Addr()
			for next := last.Next(); next.IsValid() && p.Contains(next); next = next.Next() {
				last = next
			}
			out = append(out, p.Addr().String()+"-"+last.String())
		case !strings.Contains(item, "-"):
			out = append(out, item+"-"+item)
		default:
			out = append(out, item)
		}
	}
	return out
}

func vpcJSON(o *objects, v *fakeVPC) map[string]any {
	sc := o.scope
	groups := v.securityGroups
	if groups == nil {
		groups = []string{}
	}
	out := networkObjectJSON(v.id, v.uid, v.state, projectPath(sc.region, sc.project)+vpcsSegment+v.id)
	out["region"] = sc.region
	out["projectId"] = sc.project
	out["displayName"] = "fabric"
	out["backend"] = v.backend
	out["ownerKind"] = v.ownerKind
	out["ownerId"] = v.ownerUID
	out["securityGroups"] = groups
	out["systemTags"] = map[string]string{}
	out["ufoCrName"] = ufoCRName(v.id)
	if v.state == "failed" {
		out["stateMessage"] = "the security group render did not land"
	}
	return out
}

func ufoCRName(vpc string) string {
	return strings.ReplaceAll(vpc, "-", "_")
}

var addressPools = append([]map[string]any{
	{
		"id": "tenant", "displayName": "Tenant subnets", "description": "Subnets a tenant makes itself",
		"ipVersion": "IPV4",
		"prefixes":  []string{"10.0.0.0/8"}, "minPrefixLength": 16, "maxPrefixLength": 28,
		"routable": true, "state": "active", "excludeRanges": []string{},
	},
	{
		"id": "cluster-local", "displayName": "Cluster-local", "description": "Traffic that stays inside the cluster",
		"ipVersion": "IPV4",
		"prefixes":  []string{"192.168.0.0/16"}, "minPrefixLength": 20, "maxPrefixLength": 30,
		"routable": false, "state": "active", "excludeRanges": []string{},
	},
	{
		"id": "vip", "displayName": "Control-plane VIPs", "description": "Addresses the control plane answers on",
		"ipVersion": "IPV4",
		"prefixes":  []string{"198.51.100.0/24"}, "minPrefixLength": 32, "maxPrefixLength": 32,
		"routable": true, "state": "active",
		"excludeRanges": []string{"198.51.100.1"},
	},
}, generatedAddressPools(498)...)

func generatedAddressPools(n int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		id := fmt.Sprintf("filler-%03d", i)
		out = append(out, map[string]any{
			"id": id, "displayName": "Filler " + strconv.Itoa(i), "ipVersion": "IPV4",
			"prefixes":        []string{fmt.Sprintf("100.%d.%d.0/24", 64+i/256, i%256)},
			"minPrefixLength": 24, "maxPrefixLength": 28,
			"routable": false, "state": "active", "excludeRanges": []string{},
		})
	}
	return out
}

func (s *state) listAddressPools(w http.ResponseWriter, r *http.Request) {
	all := make([]any, 0, len(addressPools))
	for _, pool := range addressPools {
		all = append(all, addressPoolInRegion(pool, r.PathValue("region")))
	}
	addressPoolList.serve(w, r, all)
}

func findAddressPool(id string) (map[string]any, bool) {
	for _, pool := range addressPools {
		if pool["id"] == id {
			return pool, true
		}
	}
	return nil, false
}

func (s *state) getAddressPool(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, pool := range addressPools {
		if pool["id"] == id {
			writeJSON(w, http.StatusOK, addressPoolInRegion(pool, r.PathValue("region")))
			return
		}
	}
	apiError(w, http.StatusNotFound, "NOT_FOUND", "no such address pool")
}

func addressPoolInRegion(pool map[string]any, region string) map[string]any {
	payload := maps.Clone(pool)
	payload["selfLink"] = k0rdent.Operations["getAddressPool"].Route().Path(map[string]string{
		"region": region,
		"id":     fmt.Sprint(pool["id"]),
	})
	return payload
}

const vpcLockLostMarker = "fake-vpc-lock-lost"

func (s *state) loseVPCLockOnce(sc scope, key string) bool {
	full := sc.region + "/" + sc.project + "/" + key
	if s.lockLost[full] {
		return false
	}
	if s.lockLost == nil {
		s.lockLost = map[string]bool{}
	}
	s.lockLost[full] = true
	return true
}

type fakePeering struct {
	uid         string
	id          string
	vpc         string
	remoteVPC   string
	displayName *string
	description *string
	tags        map[string]string
	state       string
	reads       int
}

func (s *state) listVPCPeerings(w http.ResponseWriter, r *http.Request) {
	serveObjects(s, w, r, peeringKind, peeringList, peeringJSON, nil)
}

func (s *state) createVPCPeering(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          *string            `json:"id"`
		RemoteVpc   string             `json:"remoteVpc"`
		DisplayName *string            `json:"displayName"`
		Description *string            `json:"description"`
		Tags        *map[string]string `json:"tags"`
		SelfLink    *string            `json:"selfLink"`
		State       *string            `json:"state"`
		LocalVpc    *string            `json:"localVpc"`
		ProjectID   *string            `json:"projectId"`
		Region      *string            `json:"region"`
	}
	if !decode(w, r, &body) {
		return
	}
	for _, f := range []struct {
		name    string
		present bool
	}{
		{"selfLink", body.SelfLink != nil}, {"state", body.State != nil},
		{"localVpc", body.LocalVpc != nil}, {"projectId", body.ProjectID != nil},
		{"region", body.Region != nil},
	} {
		if name := f.name; f.present {
			apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT",
				name+" is server-owned and is rejected on create, not ignored")
			return
		}
	}
	if body.RemoteVpc == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "remoteVpc is required")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o, vpc, ok := peeringKind.admit(s, w, r)
	if !ok {
		return
	}
	if !strings.HasPrefix(vpcPath(body.RemoteVpc), regionPath(o.scope.region)+"/projects/") ||
		!strings.Contains(vpcPath(body.RemoteVpc), vpcsSegment) {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"remoteVpc must be /v1/regions/{region}/projects/{project}/networking/vpcs/{id}, in this VPC's region")
		return
	}
	if vpcPath(body.RemoteVpc) == projectPath(o.scope.region, o.scope.project)+vpcsSegment+vpc {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"remoteVpc must not be the local VPC")
		return
	}
	ownPrefix := projectPath(o.scope.region, o.scope.project) + vpcsSegment
	if remote, own := strings.CutPrefix(vpcPath(body.RemoteVpc), ownPrefix); own {
		if _, found := vpcKind.stateIn(o, remote); !found {
			message := fmt.Sprintf("validation: remoteVpc %q not found in project %q", remote, o.scope.project)
			errorEnvelope(w, http.StatusUnprocessableEntity, "", message,
				[]any{errorDetail{Reason: "INVALID_ARGUMENT", Message: message}})
			return
		}
	}

	if body.ID != nil && strings.Contains(*body.ID, vpcLockLostMarker) && s.loseVPCLockOnce(o.scope, vpc+"/"+*body.ID) {
		errorEnvelope(w, http.StatusServiceUnavailable, "", "service temporarily unavailable", nil)
		return
	}

	id, ok := peeringKind.claim(s, w, o, vpc, body.ID)
	if !ok {
		return
	}

	p := &fakePeering{
		uid: o.newUID("vpc_peering", vpc+"/"+id),
		id:  id, vpc: vpc, remoteVPC: body.RemoteVpc,
		displayName: body.DisplayName, description: body.Description, tags: orZero(body.Tags),
		state: "creating",
	}
	peeringKind.put(o, vpc, id, p)

	writeJSON(w, http.StatusCreated, peeringJSON(o, p))
}

func vpcPath(ref string) string {
	if i := strings.Index(ref, "://"); i >= 0 {
		if j := strings.Index(ref[i+3:], "/"); j >= 0 {
			ref = ref[i+3+j:]
		}
	}
	return strings.TrimSuffix(ref, "/")
}

func (s *state) getVPCPeering(w http.ResponseWriter, r *http.Request) {
	serveObject(s, w, r, peeringKind, peeringJSON)
}

func (s *state) deleteVPCPeering(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	p, where, ok := peeringKind.find(w, r, o)
	if !ok || !peeringKind.admitDelete(w, where, p) {
		return
	}
	peeringKind.tearDown(o, where, p)
	w.WriteHeader(http.StatusNoContent)
}

func peeringJSON(o *objects, p *fakePeering) map[string]any {
	sc := o.scope
	local := projectPath(sc.region, sc.project) + vpcsSegment + p.vpc
	out := networkObjectJSON(p.id, p.uid, p.state, local+"/peerings/"+p.id)
	out["region"] = sc.region
	out["projectId"] = sc.project
	out["remoteVpc"] = p.remoteVPC
	out["localVpc"] = local
	out["systemTags"] = map[string]string{}
	out["tags"] = networkTags(p.tags)
	failureDetail(p.state, out)
	setPresent(out, "displayName", p.displayName)
	setPresent(out, "description", p.description)
	return out
}

func (s *state) setVPCSecurityGroups(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SecurityGroups *[]string `json:"securityGroups"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.SecurityGroups == nil {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"securityGroups is required; omitting it is not read as 'change nothing'")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)

	// NOT_FOUND in details, as recorded, which find's 404 leaves out.
	target, found := o.vpcs[at{id: r.PathValue("id")}]
	if !found {
		vpcKind.missingOnCreate(w, r.PathValue("id"))
		return
	}
	if target.backend != "nico" {
		apiError(w, http.StatusConflict, "CONFLICT",
			"the VPC is not on a fabric backend that carries security groups")
		return
	}

	if target.state == "updating" {
		inUse(w, "the VPC already has a binding change in flight, so wait for it to settle and retry")
		return
	}

	if !o.admitVPCBindingGroups(w, target, *body.SecurityGroups) {
		return
	}

	if len(*body.SecurityGroups) == 0 && target.defaultGroup == "" {
		inUse(w, fmt.Sprintf("conflict: vpc %q has no default security group to fall back to, so its "+
			"groups cannot be cleared; attach a group explicitly", target.id))
		return
	}
	target.securityGroups = *body.SecurityGroups
	if len(target.securityGroups) == 0 {
		target.securityGroups = []string{target.defaultGroup}
	}
	target.state, target.reads = "updating", 0
	target.render.begin(target.securityGroups...)

	writeJSON(w, http.StatusAccepted, vpcJSON(o, target))
}

func (o *objects) admitVPCBindingGroups(w http.ResponseWriter, target *fakeVPC, groups []string) bool {
	var unknown []string
	foreign := ""
	for _, group := range groups {
		if held, known := o.groupsSec[at{id: group}]; !known {
			unknown = append(unknown, group)
		} else if foreign == "" && held.ownerKind == "vpc" && held.ownerID != target.uid {
			foreign = group
		}
	}
	if len(unknown) > 0 {
		errorEnvelope(w, http.StatusUnprocessableEntity, "",
			"validation: unknown security group(s): "+strings.Join(unknown, ", "), nil)
		return false
	}
	if foreign != "" {
		errorEnvelope(w, http.StatusUnprocessableEntity, "", fmt.Sprintf(
			"validation: security group %q is the platform-managed default of a different VPC and "+
				"cannot be attached to vpc %q; send an empty list to reinstate this VPC's own default",
			foreign, target.id), nil)
		return false
	}
	return true
}

func allocateInPool(prefix string, seq, length int) (cidr, last string) {
	base := netip.MustParsePrefix(prefix).Masked()
	start := base.Addr().As4()
	first := uint64(start[0])<<24 | uint64(start[1])<<16 | uint64(start[2])<<8 | uint64(start[3])
	size := uint64(1) << (32 - length)
	blocks := uint64(1) << (length - base.Bits())
	var index uint64
	if seq > 0 {
		index = uint64(seq - 1)
	}
	at := first + (index%blocks)*size

	addr := func(v uint64) netip.Addr {
		return netip.AddrFrom4([4]byte{byte(v >> 24 & 0xff), byte(v >> 16 & 0xff), byte(v >> 8 & 0xff), byte(v & 0xff)})
	}
	cidr = netip.PrefixFrom(addr(at), length).String()
	if length < 31 {
		last = addr(at + size - 2).String()
	}
	return cidr, last
}
