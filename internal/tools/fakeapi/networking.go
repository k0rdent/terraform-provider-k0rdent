package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// The networking slice of the fake: tenant networks, the subnets allocated
// inside them, and the read-only VPCs the cluster workflow creates.
//
// Same rule as the rest of the file: the fake must not agree with itself. Four
// hazards are modelled here, each of them the reading that breaks a provider
// which simply echoes what it was sent.

type fakeNetwork struct {
	id          string
	uid         string
	kind        string // evpn, infiniband, nvlink
	displayName *string
	description *string
	tags        map[string]string

	// EVPN
	serviceType string
	mtu         *int
	dhcpEnabled *bool
	dnsServers  *[]string
	vlanID      string // as the create sent it, "auto" included, or "" for none

	// InfiniBand
	partition string
	pkey      string
	index0    *bool
	ipOverIB  *bool

	clusterID string // non-empty when the cluster lifecycle owns this, not the tenant
	// What a network the cluster lifecycle made carries beside clusterID: the
	// UFO Vpc CR name it attaches to and the networkSchema entry it came from.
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
	schemaEntry    string // the network schema's vpcs[] entry it was made for
	backend        string // "nico" carries security groups; "ufo" answers 409
	securityGroups []string
	// defaultGroup is the id of the VPC's own default security group, which
	// an empty binding puts back. Empty on a `ufo` VPC, which has none.
	defaultGroup string
	state        string
	reads        int
}

// vpcForOwner is how a VPC comes into being. There is no create operation: the
// cluster and instance-group workflows make one, which is exactly why
// the provider exposes VPCs as a data source and not a resource.
//
// The id is generated, as API v1.3.0 generates it, and never carries the
// owner's id: the owner is linked only by `ownerKind` and `ownerId`, the
// owner's uid. A provider or a test that built `vpc-<cluster id>` would pass
// against a fake that named it so and fail on a platform. See vpcIDFor.
//
// API v1.3.0 makes one VPC per `vpcs[]` entry in the owner's network schema
// and keys it by owner kind, owner uid and that entry
// (services/compute/db/queries/vpcs.sql, the VPC upsert). Every cluster type
// the fake serves has one entry, fabric, so an owner gets one VPC, found the
// same way.
func (o *objects) vpcForOwner(ownerKind, ownerID, ownerUID string) *fakeVPC {
	vpc := vpcIDFor(ownerKind, ownerUID, ownerVPCEntry)
	// The fabric backend, which used to be the constant "nico" for every VPC.
	// Only a `nico` VPC can carry security groups, the provider has a dedicated
	// 409 handler that says so, and with one backend in the fake that handler
	// could never fire. An owner id carrying the marker lands on `ufo` instead.
	backend := "nico"
	if strings.Contains(ownerID, ufoBackendMarker) {
		backend = "ufo"
	}
	v := &fakeVPC{
		id: vpc, uid: uidFor(o.scope, "vpc", vpc), backend: backend,
		owner: ownerID, ownerKind: ownerKind, ownerUID: ownerUID, schemaEntry: ownerVPCEntry,
		securityGroups: []string{}, state: "active",
	}
	o.vpcs[at{id: vpc}] = v

	// The network and subnet the workflow creates, unless the owner id
	// asks for a VPC with none. Both are the platform's, not the tenant's, and
	// the tenant API answers 409 to any write.
	var prefixes []string
	// Their ids are generated apart from the VPC's, as API v1.3.0 generates
	// them (services/compute/internal/service/network.go,
	// subnet_cluster_owned.go), and their clusterId is the owner's uid.
	if !strings.Contains(ownerID, noSubnetsMarker) {
		network, subnet := generatedID("net", vpc+"/cluster-net"), generatedID("sn", vpc+"/cluster-subnet")
		o.networks[at{id: network}] = &fakeNetwork{
			id: network, uid: o.newUID("network", network),
			kind: "evpn", serviceType: "l2vpn", vlanID: "4002",
			clusterID: ownerUID, vpc: ufoCRName(vpc), schemaEntryID: "cluster-net",
			state: "active", displayName: ptr("cluster network"),
		}
		o.subnets[at{network, subnet}] = &fakeSubnet{
			id: subnet, uid: o.newUID("subnet", network+"/"+subnet), network: network,
			prefixLength: 24,
			cidr:         "10.90.0.0/24", clusterID: ownerUID, schemaEntryID: "cluster-subnet", state: "active",
			displayName: ptr("cluster subnet"),
		}
		prefixes = append(prefixes, "10.90.0.0/24")
	}

	// The contract: "Only VPCs on the `nico` fabric backend get one."
	if backend != "nico" {
		return v
	}
	g := defaultGroup(v, prefixes)
	if g == nil {
		return v
	}
	g.uid = o.newUID("security group", g.id)
	o.groupsSec[at{id: g.id}] = g
	v.defaultGroup = g.id
	v.securityGroups = []string{g.id}
	return v
}

// ownerVPCEntry is the one `vpcs[]` entry in every network schema the fake
// serves, named as API v1.3.0's seed cluster type names it.
const ownerVPCEntry = "fabric"

// vpcIDFor is the id of the VPC an owner's workflow makes for a schema entry:
// `vpc-` and 26 characters of lowercase Crockford base32, the form API v1.3.0
// answers on kind (`vpc-4xgsy7236e8rp8epvwrn18tbxr`). The platform's is
// random. This one is a hash of the owner's uid and the entry, so a run reads
// the same id every time, and an owner made again under the same id, which
// gets a new uid, gets a new VPC.
func vpcIDFor(ownerKind, ownerUID, entry string) string {
	return generatedID("vpc", ownerKind+"/"+ownerUID+"/"+entry)
}

// generatedID is prefix, a dash and 26 characters of lowercase Crockford
// base32 hashed from seed: the shape of the ids API v1.3.0 generates for the
// VPCs, networks (`net-`) and subnets (`sn-`) a cluster's workflow makes.
func generatedID(prefix, seed string) string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	sum := sha256.Sum256([]byte(seed))
	// 26 characters of 5 bits each take 130 bits, read off the hash's first
	// 17 bytes.
	out := make([]byte, 26)
	for i := range out {
		bit := i * 5
		v := (uint16(sum[bit/8])<<8 | uint16(sum[bit/8+1])) >> (11 - bit%8) & 0x1f
		out[i] = alphabet[v]
	}
	return prefix + "-" + string(out)
}

// vpcOwnedBy is the VPC an owner's workflow made for a schema entry, found the
// way the platform keys it: by `ownerKind`, the owner's uid and the entry.
// It's nil when there is none.
func (o *objects) vpcOwnedBy(ownerKind, ownerUID, entry string) *fakeVPC {
	for _, v := range o.vpcs {
		if v.ownerKind == ownerKind && v.ownerUID == ownerUID && v.schemaEntry == entry {
			return v
		}
	}
	return nil
}

// dropOwnedVPC takes away every VPC an owner's workflow made, with the
// networks, subnets and default groups that came with them. The caller holds
// s.mu.
func (o *objects) dropOwnedVPC(ownerKind, ownerUID string) {
	for _, v := range o.vpcs {
		if v.ownerKind == ownerKind && v.ownerUID == ownerUID {
			o.dropOwnerNetwork(v.id)
			o.dropVPC(v.id)
		}
	}
}

// maxDefaultGroupPrefixes is the most distinct subnet prefixes a default
// group's rules can cover on API v1.3.0-rc.4. The full mesh for 17 would be
// 289 ingress rules, over the 256 a group holds.
const maxDefaultGroupPrefixes = 16

// defaultGroup is a VPC's default security group, as the k0rdent API
// v1.3.0-rc.4 makes it: one per VPC, owned by it, and bound to it. It's nil
// for a VPC with no subnet prefixes or more than maxDefaultGroupPrefixes,
// which gets no default group and starts with an empty binding.
//
// The id is `<vpc id>-<8 random hex>-default`. It's random upstream so a
// tenant group can't claim it first, which also means nothing can derive it:
// read it off the VPC's binding, or find the group whose ownerId is the VPC's
// uid. A provider or a test that wrote the id out would pass against a fixed
// one and fail on a platform.
//
// The rules come from the VPC's subnet prefixes, deduplicated and sorted as
// strings: an `intra-vpc-<i>` ingress permit for every pair of them, both
// orders and each with itself, then one `intra-vpc-egress-<i>` egress permit
// from 0.0.0.0/0 to each. No allow-all egress, which rc.3 dropped.
//
// It's made `active`. rc.3 makes it `creating` and settles it at once, and the
// recorded read shows `active`.
func defaultGroup(v *fakeVPC, prefixes []string) *fakeSecurityGroup {
	const suffix = "-default"
	random := make([]byte, 4)
	_, _ = rand.Read(random)
	// The VPC id is cut to fit 63 characters, never the other two parts.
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

// dropVPC takes a VPC away with its owner, and its default group with it:
// "removed only when its VPC is". The caller holds s.mu.
func (o *objects) dropVPC(id string) {
	if v, ok := o.vpcs[at{id: id}]; ok && v.defaultGroup != "" {
		delete(o.groupsSec, at{id: v.defaultGroup})
	}
	delete(o.vpcs, at{id: id})
}

// dropOwnerNetwork takes away the network and subnet vpcForOwner made for an
// owner's VPC. On API v1.3.0-rc.7 on kind, the project's network list holds
// none for a cluster or an instance group once it's gone. Only the platform's
// own subnets go. A tenant's can't be there, since createSubnet refuses one under
// an owner's network. The caller holds s.mu.
func (o *objects) dropOwnerNetwork(vpc string) {
	for key, n := range o.networks {
		if n.clusterID == "" || n.vpc != ufoCRName(vpc) {
			continue
		}
		for k, sub := range o.subnets {
			if k.parent == key.id && sub.clusterID != "" {
				delete(o.subnets, k)
			}
		}
		if len(subnetKind.under(o, key.id)) == 0 {
			delete(o.networks, key)
		}
	}
}

// refusePlatformWrite writes v1.3.0-rc.7's 409 for a tenant write to a network
// or subnet a cluster made, and reports whether it did. Those are the
// platform's: the cluster's workflow makes and removes them.
func refusePlatformWrite(w http.ResponseWriter, clusterID, message string) bool {
	if clusterID == "" {
		return false
	}
	recordedConflict(w, "immutable field: "+message, "CONFLICT_IMMUTABLE")
	return true
}

func ptr[T any](v T) *T { return &v }

func (s *state) listNetworks(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	networks, _ := networkKind.list(w, r, o)

	items := make([]any, 0, len(networks))
	for _, n := range networks {
		items = append(items, networkJSON(o, n))
	}
	networkList.serve(w, r, items)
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
	if body.Type == "evpn" && (body.Evpn == nil || body.Evpn.Type == "") {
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
		state: "creating",
	}
	if body.Tags != nil {
		n.tags = *body.Tags
	}

	switch body.Type {
	case "evpn":
		n.serviceType = body.Evpn.Type
		// API v1.3.0 stores the create request's fabric and never rewrites
		// it, so `vlan.id` reads back as it was sent, `"auto"` included, on
		// every landscape (services/compute/internal/service/network.go,
		// CreateNetwork). The contract also lets a platform report the id it
		// picked, so a display name carrying vlanResolves answers `"auto"`
		// with 4001, which is the reading where a provider that wrote the
		// response into the attribute the user configured would propose a
		// replacement on every plan.
		if body.Vlan != nil && body.Vlan.ID != nil {
			n.vlanID = *body.Vlan.ID
		}
		if n.vlanID == "auto" && nameCarries(body.DisplayName, vlanResolves) {
			n.vlanID = "4001"
		}
	case "infiniband":
		if body.Infiniband != nil {
			if body.Infiniband.Partition != nil {
				n.partition = *body.Infiniband.Partition
			}
			n.index0, n.ipOverIB = body.Infiniband.Index0, body.Infiniband.IPOverIB
		}
		// API v1.3.0 stores the PKey the create sent and reports it back
		// unchanged, and reports none when none was sent, whichever backend
		// serves the network: a backend that ignores it (NICo) or allocates
		// one (UFO) does so out of the API's sight.
		if body.Infiniband != nil && body.Infiniband.Pkey != nil {
			n.pkey = *body.Infiniband.Pkey
		}
	case "nvlink":
		if body.Nvlink != nil && body.Nvlink.Partition != nil {
			n.partition = *body.Nvlink.Partition
		}
	}

	networkKind.put(o, "", id, n)
	writeJSON(w, http.StatusCreated, networkJSON(o, n))
}

func (s *state) getNetwork(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	if n, ok := networkKind.read(w, r, o); ok {
		writeJSON(w, http.StatusOK, networkJSON(o, n))
	}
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
	// ASSUMPTION: updateNetwork is a PATCH like updateSecurityGroup, whose
	// contract says only the fields present change and an empty value clears
	// one. updateNetwork's own contract does not say how to clear a field.
	n.displayName = patchString(n.displayName, body.DisplayName)
	n.description = patchString(n.description, body.Description)
	if body.Tags != nil {
		n.tags = *body.Tags
		if len(n.tags) == 0 {
			n.tags = nil
		}
	}
	// v1.3.0-rc.3 writes the three fields in place, in any state, and starts
	// no workflow, so the network keeps its state: a `failed` one stays
	// `failed`.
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
	// A network with subnets in it is not deletable. A silent cascade would
	// hide an ordering bug in the provider's dependency graph until a real
	// landscape returned the 409.
	if held := subnetKind.under(o, n.id); len(held) > 0 {
		apiError(w, http.StatusConflict, "CONFLICT",
			"the network still holds subnet "+held[0].id)
		return
	}
	networkKind.tearDown(o, where, n)
	w.WriteHeader(http.StatusNoContent)
}

func (s *state) listSubnets(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subnets, ok := subnetKind.list(w, r, s.in(r))
	if !ok {
		return
	}
	items := make([]any, 0, len(subnets))
	for _, sub := range subnets {
		items = append(items, subnetJSON(sub))
	}
	subnetList.serve(w, r, items)
}

func (s *state) createSubnet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID              *string   `json:"id"`
		AddressPool     string    `json:"addressPool"`
		PrefixLength    int       `json:"prefixLength"`
		AllocateGateway *bool     `json:"allocateGateway"`
		ExcludeRanges   *[]string `json:"excludeRanges"`
		DisplayName     *string   `json:"displayName"`
		Description     *string   `json:"description"`
		// The contract takes tags on a subnet's create. The provider sends
		// only its create token there, and reads it back after a lost answer.
		Tags *map[string]string `json:"tags"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.AddressPool == "" {
		apiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "addressPool is required")
		return
	}
	// Against the named pool's own bounds, not a global 1..32: a provider that
	// never reads minPrefixLength has to fail here.
	pool, ok := findAddressPool(body.AddressPool)
	if !ok {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"addressPool does not resolve in this region: "+body.AddressPool)
		return
	}
	// Asserted rather than ignored: these come from the literal catalog above,
	// so a failure here is a typo in this file and should say so loudly rather
	// than silently validating against zero.
	minLen, minOK := pool["minPrefixLength"].(int)
	maxLen, maxOK := pool["maxPrefixLength"].(int)
	prefixes, prefixesOK := pool["prefixes"].([]string)
	if !minOK || !maxOK || !prefixesOK || len(prefixes) == 0 {
		apiError(w, http.StatusInternalServerError, "INTERNAL",
			fmt.Sprintf("the fake's pool %v has no integer prefix bounds or no prefix", pool["id"]))
		return
	}
	if body.PrefixLength < minLen || body.PrefixLength > maxLen {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			fmt.Sprintf("prefixLength %d is outside pool %v's range of %d to %d",
				body.PrefixLength, pool["id"], minLen, maxLen))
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
	// API v1.3.0 takes only a pool's URI and refuses a bare id with this 422,
	// once the network has passed its checks (services/compute/internal/service/subnet.go,
	// CreateSubnet). It also refuses a pool in another region, which this
	// fake's one-region pool catalog doesn't model.
	if _, _, isURI := addressPoolURI(body.AddressPool); !isURI {
		message := "validation: addressPool is not a valid AddressPool URI"
		errorEnvelope(w, http.StatusUnprocessableEntity, "", message,
			[]any{errorDetail{Reason: "INVALID_ARGUMENT", Message: message}})
		return
	}
	id, ok := subnetKind.claim(s, w, o, network, body.ID)
	if !ok {
		return
	}

	s.subnetSeq++
	// ASSUMPTION: `excludeRanges` is not echoed on read, so nothing from
	// body.ExcludeRanges is stored. The contract declares the field on the
	// create request and on the resource and does not say the values
	// round-trip; a provider that overwrote its state from the response would
	// drop the user's ranges and propose recreating the subnet.
	sub := &fakeSubnet{
		id: id, uid: o.newUID("subnet", network+"/"+id), network: network, addressPool: body.AddressPool,
		prefixLength: body.PrefixLength,
		displayName:  body.DisplayName, description: body.Description,
		tags: derefTags(body.Tags),
		// The contract says the CIDR is "empty until `state=active`". A
		// provider that writes the create response straight to state records
		// an empty `cidr` and never corrects it.
		state: "creating",
	}
	// ASSUMPTION: `excludeRanges` is on the resource, so a read returns it, but
	// the contract does not say in which of its three spellings. It comes back
	// as `a-b` ranges, the reading that breaks a provider comparing strings.
	if body.ExcludeRanges != nil {
		sub.excludeRanges = asRanges(*body.ExcludeRanges)
	}
	// "Server-allocated from the AddressPool": a block inside the pool's
	// prefix, so a subnet never reads back outside the pool it came from.
	cidr, last := allocateInPool(prefixes[0], s.subnetSeq, body.PrefixLength)
	sub.cidr = cidr
	// "Server-populated when the parent AddressPool is routable and the create
	// request set `allocateGateway: true`", the last usable host address.
	if body.AllocateGateway != nil && *body.AllocateGateway && poolIsRoutable(body.AddressPool) {
		sub.gateway = last
	}
	subnetKind.put(o, network, id, sub)

	writeJSON(w, http.StatusCreated, subnetJSON(sub))
}

func (s *state) getSubnet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sub, ok := subnetKind.read(w, r, s.in(r)); ok {
		writeJSON(w, http.StatusOK, subnetJSON(sub))
	}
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
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	vpcs, _ := vpcKind.list(w, r, o)

	// The owner filters match the owner's uid, as the contract says.
	items := make([]any, 0, len(vpcs))
	for _, v := range vpcs {
		if c := r.URL.Query().Get("clusterId"); c != "" && (v.ownerKind != "cluster" || v.ownerUID != c) {
			continue
		}
		if g := r.URL.Query().Get("instanceGroupId"); g != "" && (v.ownerKind != "instance_group" || v.ownerUID != g) {
			continue
		}
		items = append(items, vpcJSON(o.scope, v))
	}
	vpcList.serve(w, r, items)
}

func (s *state) getVPC(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o := s.in(r)
	if v, ok := vpcKind.read(w, r, o); ok {
		writeJSON(w, http.StatusOK, vpcJSON(o.scope, v))
	}
}

// orEmpty is a stored optional string as the platform reads it back.
func orEmpty(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// networkJSON is a network as API v1.3.0-rc.5 answers it (mapNetwork,
// services/compute/internal/service/network.go:707-768, and the Network model,
// services/compute/internal/model/model.go:1445-1470): `uid`, both timestamps
// and the network's subnets always, `[]` on the create, and `vpc` and
// `schemaEntryId` only on a network the cluster lifecycle made.
func networkJSON(o *objects, n *fakeNetwork) map[string]any {
	subnets := []any{}
	for _, sub := range subnetKind.under(o, n.id) {
		subnets = append(subnets, subnetJSON(sub))
	}
	out := map[string]any{
		"id":        n.id,
		"uid":       n.uid,
		"type":      n.kind,
		"state":     n.state,
		"selfLink":  "/v1/networking/networks/" + n.id,
		"subnets":   subnets,
		"createdAt": fixedTime,
		"updatedAt": fixedTime,
		// A server-owned tag alongside whatever the tenant set. The provider
		// must not fold this into `tags`, or every plan proposes removing it.
		"systemTags": map[string]string{"managed-by": "fakeapi"},
	}
	failureDetail(n.state, out)
	if n.clusterID != "" {
		out["clusterId"] = n.clusterID
		out["vpc"] = n.vpc
		out["schemaEntryId"] = n.schemaEntryID
	}
	// The platform answers an unset name or description as "", and unset tags
	// as {}, not by leaving them out (the k0rdent API v1.3.0-dev.3 on kind). A
	// provider that read those back as values fails its first apply on a
	// configuration that set none of them.
	out["displayName"] = orEmpty(n.displayName)
	out["description"] = orEmpty(n.description)
	out["tags"] = map[string]string{}
	if n.tags != nil {
		out["tags"] = n.tags
	}

	switch n.kind {
	case "evpn":
		out["evpn"] = map[string]any{"type": n.serviceType}
		if n.vlanID != "" {
			out["vlan"] = map[string]any{"id": n.vlanID}
		}
		if n.mtu != nil {
			out["mtu"] = *n.mtu
		}
		if n.dhcpEnabled != nil {
			out["dhcpEnabled"] = *n.dhcpEnabled
		}
		if n.dnsServers != nil {
			out["dnsServers"] = *n.dnsServers
		}
	case "infiniband":
		// An unset attribute is left out, as the model's omitempty says
		// (NetworkInfiniBand, services/compute/internal/model/model.go:1493):
		// the schema's own infiniband entry answers an empty object, as the
		// prod landscape's leftover InfiniBand network does.
		ib := map[string]any{}
		if n.pkey != "" {
			ib["pkey"] = n.pkey
		}
		if n.partition != "" {
			ib["partition"] = n.partition
		}
		if n.index0 != nil {
			ib["index0"] = *n.index0
		}
		if n.ipOverIB != nil {
			ib["ipOverIb"] = *n.ipOverIB
		}
		out["infiniband"] = ib
	case "nvlink":
		if n.partition != "" {
			out["nvlink"] = map[string]any{"partition": n.partition}
		}
	}
	return out
}

// subnetJSON is a subnet as API v1.3.0-rc.5 answers it (mapSubnet,
// services/compute/internal/service/network.go:778-840): `uid` and both
// timestamps always, `schemaEntryId` only on a subnet the cluster lifecycle
// made, and `ipVersion` beside the CIDR, which stay NULL until the create
// settles `active` (services/compute/db/queries/subnets.sql:78,
// subnet_callback.sql:37) and are left out until then.
func subnetJSON(sub *fakeSubnet) map[string]any {
	out := map[string]any{
		"id":           sub.id,
		"uid":          sub.uid,
		"prefixLength": sub.prefixLength,
		"state":        sub.state,
		"network":      "/v1/networking/networks/" + sub.network,
		"selfLink":     "/v1/networking/networks/" + sub.network + "/subnets/" + sub.id,
		"createdAt":    fixedTime,
		"updatedAt":    fixedTime,
	}
	// A subnet the cluster lifecycle made has no pool: API v1.3.0 stores
	// none for it (services/compute/internal/service/subnet_cluster_owned.go),
	// so the field is left out.
	if sub.addressPool != "" {
		out["addressPool"] = sub.addressPool
	}
	failureDetail(sub.state, out)
	if sub.clusterID != "" {
		out["clusterId"] = sub.clusterID
		out["schemaEntryId"] = sub.schemaEntryID
	}
	if sub.state == "active" {
		out["ipVersion"] = "ipv4"
		out["cidr"] = sub.cidr
		if sub.gateway != "" {
			out["gateway"] = sub.gateway
		}
	}
	// Required since v1.3.0-dev.4: `[]` when none are excluded.
	out["excludeRanges"] = []string{}
	if sub.excludeRanges != nil {
		out["excludeRanges"] = sub.excludeRanges
	}
	// "" when unset, as networkJSON. Kind answers unset tags and system tags
	// as {}, and a create that sends tags gets them back.
	out["displayName"] = orEmpty(sub.displayName)
	out["description"] = orEmpty(sub.description)
	if sub.tags != nil {
		out["tags"] = sub.tags
	} else {
		out["tags"] = map[string]string{}
	}
	out["systemTags"] = map[string]string{}
	return out
}

// derefTags is a create's tags, nil when it sent none.
func derefTags(p *map[string]string) map[string]string {
	if p == nil {
		return nil
	}
	return *p
}

// asRanges respells each exclude entry as `first-last`.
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

func vpcJSON(sc scope, v *fakeVPC) map[string]any {
	return map[string]any{
		"id":  v.id,
		"uid": v.uid,
		// The real API names an owned VPC after the networkSchema.vpcs[]
		// entry it was made from: "fabric" for every VPC on the v1.3.0-rc.5
		// kind stack, whose seed type has one entry of that id.
		"displayName": "fabric",
		"backend":     v.backend,
		"ownerKind":   v.ownerKind,
		"ownerId":     v.ownerUID,
		// Never empty: clearing the binding reinstates the DEFAULT group, which
		// is why the provider documents this list as always populated.
		"securityGroups": v.securityGroups,
		"state":          v.state,
		// getVPC's path, which is the contract's example and remoteVpc's shape.
		"selfLink":  "/v1/regions/" + sc.region + "/projects/" + sc.project + "/networking/vpcs/" + v.id,
		"ufoCrName": ufoCRName(v.id),
	}
}

// ufoCRName is the name of the UFO Vpc CR behind the VPC id: a VPC's
// `ufoCrName`, and the `vpc` a network the cluster lifecycle made attaches to.
func ufoCRName(vpc string) string {
	return strings.ReplaceAll(vpc, "-", "_")
}

// The address pool catalog, deliberately more than one page. Every pool
// answers `excludeRanges`, which v1.3.0-dev.4 makes required, as `[]` when it
// excludes nothing. The three named pools carry descriptions, as a catalog a
// landscape's admin has documented does (run rapi-hw-039727 answered one on 2
// of 11 pools); a kind stack's pools carry none, so its record accepts the
// difference.
//
// ASSUMPTION: nothing in the contract says a catalog is small enough to arrive
// whole. A fake that returned everything in one page would let a provider that
// reads the first page and stops pass, and that provider then silently loses
// pools on any landscape with more of them. The provider asks for the offset
// contract's largest page, 500, and gets exactly that, so the three named pools
// are followed by 498 generated ones and the 501st is only on the second page.
var addressPools = append([]map[string]any{
	{
		"id": "tenant", "displayName": "Tenant subnets", "description": "Subnets a tenant makes itself",
		"ipVersion": "ipv4",
		"prefixes":  []string{"10.0.0.0/8"}, "minPrefixLength": 16, "maxPrefixLength": 28,
		"routable": true, "state": "active", "excludeRanges": []string{},
		"selfLink": "/v1/regions/us-texas-1/networking/address-pools/tenant",
	},
	{
		"id": "cluster-local", "displayName": "Cluster-local", "description": "Traffic that stays inside the cluster",
		"ipVersion": "ipv4",
		"prefixes":  []string{"192.168.0.0/16"}, "minPrefixLength": 20, "maxPrefixLength": 30,
		"routable": false, "state": "active", "excludeRanges": []string{},
		"selfLink": "/v1/regions/us-texas-1/networking/address-pools/cluster-local",
	},
	{
		"id": "vip", "displayName": "Control-plane VIPs", "description": "Addresses the control plane answers on",
		"ipVersion": "ipv4",
		"prefixes":  []string{"198.51.100.0/24"}, "minPrefixLength": 32, "maxPrefixLength": 32,
		"routable": true, "state": "active",
		"excludeRanges": []string{"198.51.100.1"},
		"selfLink":      "/v1/regions/us-texas-1/networking/address-pools/vip",
	},
}, generatedAddressPools(498)...)

// generatedAddressPools makes n unroutable pools that exist only to fill pages.
// Their ids sort between the named pools', so the provider's sorted list ends
// on `vip` only when it has read every page.
func generatedAddressPools(n int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		id := fmt.Sprintf("filler-%03d", i)
		out = append(out, map[string]any{
			"id": id, "displayName": "Filler " + strconv.Itoa(i), "ipVersion": "ipv4",
			"prefixes":        []string{fmt.Sprintf("100.%d.%d.0/24", 64+i/256, i%256)},
			"minPrefixLength": 24, "maxPrefixLength": 28,
			"routable": false, "state": "active", "excludeRanges": []string{},
			"selfLink": "/v1/regions/us-texas-1/networking/address-pools/" + id,
		})
	}
	return out
}

func (s *state) listAddressPools(w http.ResponseWriter, r *http.Request) {
	all := make([]any, 0, len(addressPools))
	for _, pool := range addressPools {
		all = append(all, pool)
	}
	addressPoolList.serve(w, r, all)
}

// findAddressPool resolves the selfLink or the bare id a subnet was created
// with. Both forms are accepted because the contract types the field as a URI
// and the platform has been observed answering with a relative path.
// addressPoolURI splits an address pool's URI into its region and id, as API
// v1.3.0's parseAddressPoolURI does, under either path it accepts.
func addressPoolURI(uri string) (region, id string, ok bool) {
	rest, found := strings.CutPrefix(uri, "/v1/regions/")
	if !found {
		return "", "", false
	}
	for _, middle := range []string{"/networking/address-pools/", "/compute/address-pools/"} {
		i := strings.Index(rest, middle)
		if i <= 0 {
			continue
		}
		region, id = rest[:i], rest[i+len(middle):]
		if id == "" || strings.ContainsRune(region, '/') || strings.ContainsRune(id, '/') {
			return "", "", false
		}
		return region, id, true
	}
	return "", "", false
}

func findAddressPool(ref string) (map[string]any, bool) {
	// The deprecated compute/ form of a URI names the same pool.
	_, id, isURI := addressPoolURI(ref)
	for _, pool := range addressPools {
		if pool["selfLink"] == ref || pool["id"] == ref || isURI && pool["id"] == id {
			return pool, true
		}
	}
	return nil, false
}

func (s *state) getAddressPool(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	for _, pool := range addressPools {
		if pool["id"] == id {
			writeJSON(w, http.StatusOK, pool)
			return
		}
	}
	apiError(w, http.StatusNotFound, "NOT_FOUND", "no such address pool")
}

// A peering create whose id carries this loses the race for its VPC's row
// lock the first time it is sent, and answers the 503 the contract documents:
// nothing is written and the create is safe to send again. Every later send
// of the same id goes through. A real lost lock needs another writer on the
// same VPC at the same moment, most often a run deleting the cluster that owns
// it, which a fake cannot stage, so the trigger is a marker in the id.
const vpcLockLostMarker = "fake-vpc-lock-lost"

// loseVPCLockOnce reports whether this create is the first for its key, and
// records it. The caller holds s.mu.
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
	s.mu.Lock()
	defer s.mu.Unlock()
	peerings, ok := peeringKind.list(w, r, s.in(r))
	if !ok {
		return
	}
	items := make([]any, 0, len(peerings))
	for _, p := range peerings {
		items = append(items, peeringJSON(p))
	}
	peeringList.serve(w, r, items)
}

func (s *state) createVPCPeering(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          *string            `json:"id"`
		RemoteVpc   string             `json:"remoteVpc"`
		DisplayName *string            `json:"displayName"`
		Description *string            `json:"description"`
		Tags        *map[string]string `json:"tags"`
		// Declared so the fake can refuse them. The contract sets
		// `additionalProperties: false` and says every server-owned field is
		// rejected rather than ignored, so a provider that posted back a
		// resource it had read would get a 400. Modelled because a fake that
		// quietly accepted the round trip would hide that.
		SelfLink  *string `json:"selfLink"`
		State     *string `json:"state"`
		LocalVpc  *string `json:"localVpc"`
		ProjectID *string `json:"projectId"`
		Region    *string `json:"region"`
	}
	if !decode(w, r, &body) {
		return
	}
	// In a fixed order, so a body carrying several is refused for the
	// same one every time.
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
	// The contract's shape, in the local VPC's region. A bare id isn't a
	// URI the platform can resolve.
	if !strings.HasPrefix(vpcPath(body.RemoteVpc), "/v1/regions/"+o.scope.region+"/projects/") ||
		!strings.Contains(vpcPath(body.RemoteVpc), "/networking/vpcs/") {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"remoteVpc must be /v1/regions/{region}/projects/{project}/networking/vpcs/{id}, in this VPC's region")
		return
	}
	// The whole project-scoped path, not the id: VPC ids repeat across
	// projects, and the remote may be in another one.
	if vpcPath(body.RemoteVpc) == "/v1/regions/"+o.scope.region+"/projects/"+o.scope.project+"/networking/vpcs/"+vpc {
		apiError(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT",
			"remoteVpc must not be the local VPC")
		return
	}
	// A remote in this project is looked up, and one that isn't there is
	// this 422, as v1.3.0 answers on kind. One in another project isn't
	// modelled.
	ownPrefix := "/v1/regions/" + o.scope.region + "/projects/" + o.scope.project + "/networking/vpcs/"
	if remote, own := strings.CutPrefix(vpcPath(body.RemoteVpc), ownPrefix); own {
		if _, found := vpcKind.stateIn(o, remote); !found {
			message := fmt.Sprintf("validation: remoteVpc %q not found in project %q", remote, o.scope.project)
			errorEnvelope(w, http.StatusUnprocessableEntity, "", message,
				[]any{errorDetail{Reason: "INVALID_ARGUMENT", Message: message}})
			return
		}
	}

	if body.ID != nil && strings.Contains(*body.ID, vpcLockLostMarker) && s.loseVPCLockOnce(o.scope, vpc+"/"+*body.ID) {
		// The contract's body is deliberately generic and carries no
		// Retry-After, so neither does this one.
		errorEnvelope(w, http.StatusServiceUnavailable, "", "service temporarily unavailable", nil)
		return
	}

	id, ok := peeringKind.claim(s, w, o, vpc, body.ID)
	if !ok {
		return
	}

	p := &fakePeering{
		id: id, vpc: vpc, remoteVPC: body.RemoteVpc,
		displayName: body.DisplayName, description: body.Description,
		// ASSUMPTION: this side reaches `active` on its own, with no counterpart
		// anywhere. That is what makes the half-open case invisible, and it is
		// what the contract describes: `active` means this side's declaration is
		// applied, never that traffic flows. A fake that withheld `active` until
		// both sides existed would let a provider that waits for reachability
		// pass, and that provider would hang forever on a real landscape.
		state: "creating",
	}
	if body.Tags != nil {
		p.tags = *body.Tags
	}
	peeringKind.put(o, vpc, id, p)

	writeJSON(w, http.StatusCreated, peeringJSON(p))
}

// vpcPath is a VPC reference as a path, with any scheme and host taken off
// the front, the way a gateway accepts what it issues.
func vpcPath(ref string) string {
	if i := strings.Index(ref, "://"); i >= 0 {
		if j := strings.Index(ref[i+3:], "/"); j >= 0 {
			ref = ref[i+3+j:]
		}
	}
	return strings.TrimSuffix(ref, "/")
}

func (s *state) getVPCPeering(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := peeringKind.read(w, r, s.in(r)); ok {
		writeJSON(w, http.StatusOK, peeringJSON(p))
	}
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

func peeringJSON(p *fakePeering) map[string]any {
	out := map[string]any{
		"id":        p.id,
		"remoteVpc": p.remoteVPC,
		"localVpc":  "/v1/networking/vpcs/" + p.vpc,
		"state":     p.state,
		"selfLink":  "/v1/networking/vpcs/" + p.vpc + "/peerings/" + p.id,
		// Server-owned, and deliberately not the same key as `tags`: a provider
		// that folded these in would propose removing them on every plan.
		"systemTags": map[string]string{"managed-by": "fakeapi"},
	}
	failureDetail(p.state, out)
	// ASSUMPTION: kind has no VPC to peer from, so a real peering's read is
	// unseen. Networks and subnets from the same service answer an unset name
	// or description as "" and unset tags as {}, so a peering does too here.
	out["displayName"] = orEmpty(p.displayName)
	out["description"] = orEmpty(p.description)
	out["tags"] = map[string]string{}
	if p.tags != nil {
		out["tags"] = p.tags
	}
	return out
}

// setVPCSecurityGroups replaces the whole binding.
//
// ASSUMPTION, and the one that matters: an empty list reinstates the default
// group rather than clearing the binding, and the response reports that group
// explicitly. The contract is unambiguous about it, and it is modelled because
// the damaging reading is the intuitive one: a provider whose destroy sends
// `[]` expecting an empty result would record an empty list in state and then
// disagree with the platform forever.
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

	// v1.3.0 on kind answers a binding on a missing VPC with NOT_FOUND in
	// details, as a create under one does.
	if _, ok := vpcKind.stateIn(o, r.PathValue("id")); !ok {
		vpcKind.missingOnCreate(w, r.PathValue("id"))
		return
	}
	target, _, ok := vpcKind.find(w, r, o)
	if !ok {
		return
	}
	// The real reason a binding is refused, and the one the upstream message
	// does not name. The provider attaches a warning saying which backend to
	// check; this is what makes that path reachable.
	if target.backend != "nico" {
		apiError(w, http.StatusConflict, "CONFLICT",
			"the VPC is not on a fabric backend that carries security groups")
		return
	}

	// "A second binding change while this VPC is still `updating` is refused
	// with `409` rather than queued." Without it a provider that wrote twice
	// without waiting for the first render would pass here and fail on a
	// platform.
	if target.state == "updating" {
		inUse(w, "the VPC already has a binding change in flight, so wait for it to settle and retry")
		return
	}

	// Recorded on v1.3.0-rc.3: every unknown id at once, then another VPC's
	// default, both with no reason and no details.
	var unknown []string
	for _, group := range *body.SecurityGroups {
		if _, ok := o.groupsSec[at{id: group}]; !ok {
			unknown = append(unknown, group)
		}
	}
	if len(unknown) > 0 {
		errorEnvelope(w, http.StatusUnprocessableEntity, "",
			"validation: unknown security group(s): "+strings.Join(unknown, ", "), nil)
		return
	}
	for _, group := range *body.SecurityGroups {
		// A default group binds only to its own VPC.
		if held := o.groupsSec[at{id: group}]; held.ownerKind == "vpc" && held.ownerID != target.uid {
			errorEnvelope(w, http.StatusUnprocessableEntity, "", fmt.Sprintf(
				"validation: security group %q is the platform-managed default of a different VPC and "+
					"cannot be attached to vpc %q; send an empty list to reinstate this VPC's own default",
				group, target.id), nil)
			return
		}
	}

	if len(*body.SecurityGroups) == 0 && target.defaultGroup == "" {
		// Read on API v1.3.0-rc.4: a VPC with no default refuses rather than
		// being left with no group.
		inUse(w, fmt.Sprintf("conflict: vpc %q has no default security group to fall back to, so its "+
			"groups cannot be cleared; attach a group explicitly", target.id))
		return
	}
	target.securityGroups = *body.SecurityGroups
	if len(target.securityGroups) == 0 {
		// This VPC's own default, by id, which the response names.
		target.securityGroups = []string{target.defaultGroup}
	}
	target.state, target.reads = "updating", 0

	// 202, not 200: accepted, and rendered onto the owner's bundles after.
	writeJSON(w, http.StatusAccepted, vpcJSON(o.scope, target))
}

// allocateInPool returns the seq-th block of the given length inside a pool's
// prefix, wrapping when the prefix runs out, and that block's last usable
// host address. A /31 or /32 has no host to spare, so no address.
func allocateInPool(prefix string, seq, length int) (cidr, last string) {
	base := netip.MustParsePrefix(prefix).Masked()
	start := base.Addr().As4()
	first := uint64(start[0])<<24 | uint64(start[1])<<16 | uint64(start[2])<<8 | uint64(start[3])
	size := uint64(1) << (32 - length)
	blocks := uint64(1) << (length - base.Bits())
	at := first + (uint64(seq-1)%blocks)*size

	addr := func(v uint64) netip.Addr {
		return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
	}
	cidr = netip.PrefixFrom(addr(at), length).String()
	if length < 31 {
		last = addr(at + size - 2).String()
	}
	return cidr, last
}

// poolIsRoutable reads `routable` off the catalog entry a pool URI names.
func poolIsRoutable(uri string) bool {
	if pool, ok := findAddressPool(uri); ok {
		routable, ok := pool["routable"].(bool)
		return ok && routable
	}
	return false
}
