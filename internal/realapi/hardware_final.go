package realapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

const stateCheckSuffix = ".state"

var peeringSides = []string{"cluster-to-hosts", "hosts-to-cluster"}

type snapshotChecks struct {
	found verdict
	why   []string
	notes []string
}

func (c *snapshotChecks) add(name string, found verdict, said string) {
	c.found = worst(c.found, found)
	if found != right {
		c.why = append(c.why, strings.TrimSpace(name+" "+said))
	}
}

func (w walkthroughRun) checkFinal(ctx context.Context, plan savedPlan) (verdict, []string, []string) {
	l := w.lateSnapshot(plan)
	l.final = true
	c := snapshotChecks{found: right}
	if w.build["cluster"] {
		l.checkCluster(ctx, &c)
	}
	if w.build["instance_group"] {
		l.checkGroup(ctx, &c)
	}
	if w.build["vpc_peering"] {
		l.checkPeerings(ctx, &c)
	}
	if w.build["file_store"] {
		l.checkFileStore(ctx, &c)
	}
	for _, name := range l.finalOutputs() {
		change := l.plan.Outputs[name]
		change.Before = change.After
		v, said := l.output(ctx, name, change)
		c.add("", v, said)
	}
	return c.found, c.why, c.notes
}

func (l lateValues) checkFileStore(ctx context.Context, c *snapshotChecks) {
	l.checkAttributes(ctx, c, "file_store", storeAddress,
		"state", "etag", "export_locations", "preferred_export_location", "consumer_status")
	address := resourceName(storeAddress)
	store := l.current(address)
	mount := object(store["preferred_export_location"])
	if text(mount["server"]) == "" || text(mount["path"]) == "" {
		c.add(address+".preferred_export_location", pending, "has no usable mount target")
	}
	l.checkFileStoreSpec(ctx, c, address, store)
	data := l.current("data." + address)
	for _, name := range []string{"id", "share_type", "capacity_gib", "state", "preferred_export_location"} {
		v, said := sameValue(data[name], store[name], wrong)
		if data == nil || v != right && name == "state" {
			v = pending
		}
		c.add("data."+address+"."+name, v, said)
	}
	if c.found == right {
		c.notes = append(c.notes, "the file store has the requested capacity, an export and matching Terraform reads")
	}
}

func (l lateValues) checkFileStoreSpec(ctx context.Context, c *snapshotChecks, address string, store map[string]any) {
	capacity := number(object(l.plan.Variables["file_store"].Value)["capacity_gib"])
	v, said := sameValue(number(store["capacity_gib"]), capacity, wrong)
	c.add(address+".capacity_gib", v, said)
	platform, err := l.land.store(ctx, text(store["id"]))
	if err == nil {
		v, said = sameValue(platform.CapacityGiB, capacity, wrong)
		c.add(address+".capacity_gib on platform", v, said)
	}
	shareAddress := "data." + resourceName("share_type.chosen[0]")
	shareType := text(l.current(shareAddress)["id"])
	if shareType == "" {
		c.add(shareAddress+".id", pending, "has no share type")
		return
	}
	v, said = sameValue(text(store["share_type"]), shareType, wrong)
	c.add(address+".share_type", v, said)
	if err == nil {
		v, said = sameValue(platform.ShareType, shareType, wrong)
		c.add(address+".share_type on platform", v, said)
	}
}

func (w walkthroughRun) lateRelationships(ctx context.Context, plan savedPlan, faults []planFault) snapshotChecks {
	c := snapshotChecks{found: right}
	l := w.lateSnapshot(plan)
	cluster := resourceName(clusterAddress)
	if w.build["cluster"] && slices.ContainsFunc(faults, func(f planFault) bool {
		return f.address == cluster || f.address == "output cluster" || f.address == "output kubernetes_api"
	}) {
		l.checkClusterData(&c, l.current(cluster))
	}
	if w.build["vpc_peering"] && slices.ContainsFunc(faults, peeringFault) {
		l.checkPeerings(ctx, &c)
	}
	return c
}

func peeringFault(f planFault) bool {
	if f.address == "output scorecard" && f.output != nil {
		return text(object(f.output.Before)["vpc peering"]) != text(object(f.output.After)["vpc peering"])
	}
	return f.address == "output vpc_peering" || strings.HasPrefix(f.address, resourceName("vpc_peering.this["))
}

func (l lateValues) finalOutputs() []string {
	names := []string{"ssh", "scorecard"}
	if l.build["cluster"] {
		names = append(names, "cluster", "kubernetes_api")
	}
	for _, name := range []string{"instance_group", "vpc_peering", "file_store"} {
		if l.build[name] {
			names = append(names, name)
		}
	}
	return names
}

func (l lateValues) checkAttributes(ctx context.Context, c *snapshotChecks, kind, address string, names ...string) {
	address = resourceName(address)
	state := l.current(address)
	for _, name := range names {
		v, said := l.attribute(kind, name)(ctx, nil, state)
		c.add(address+"."+name, v, said)
	}
}

func (l lateValues) checkCluster(ctx context.Context, c *snapshotChecks) {
	l.checkAttributes(ctx, c, "kubernetes_cluster", clusterAddress,
		"state", "api_endpoint", "cluster_ca_certificate", "node_count", "node_pool", "vpc")
	address := resourceName(clusterAddress)
	cluster := l.current(address)
	l.checkClusterData(c, cluster)
	platform, err := l.land.cluster(ctx, text(cluster["id"]))
	if err != nil {
		c.add(address+".uid", pending, values(cluster["uid"], "the cluster's UID"))
		return
	}
	v, said := sameValue(text(cluster["uid"]), platform.UID, wrong)
	if text(cluster["uid"]) == "" || platform.UID == "" {
		v = pending
	}
	c.add(address+".uid", v, said)
	v, said = finished(platform.State)
	c.add(address+".state on platform", v, said)
	l.checkCredentials(ctx, c, cluster, platform)
	l.checkClusterHosts(ctx, c, address, platform)
}

// checkClusterHosts compares each pool's reported size with the layout and
// checks the hosts when the platform lists them. If the platform lists no
// cluster hosts, log the absence without failing the run.
func (l lateValues) checkClusterHosts(ctx context.Context, c *snapshotChecks, address string, platform lateClusterState) {
	layout, counts := l.layout("cluster"), map[string]int{}
	for pool := range layout {
		counts[pool] = 0
	}
	for _, pool := range platform.NodePools {
		counts[pool.ID] = pool.NodeCount
	}
	v, said := sameValue(counts, layout, pending)
	c.add(address+".node_pools on platform", v, said)
	hosts, err := l.land.clusterHosts(ctx, platform.UID)
	if err == nil && len(hosts) == 0 && totalPools(layout) > 0 {
		c.notes = append(c.notes, "the platform lists no hosts for the cluster, so only its own count of each pool was compared")
		return
	}
	l.checkHosts(c, address, "cluster", hosts, err)
}

func (l lateValues) checkCredentials(ctx context.Context, c *snapshotChecks, cluster map[string]any, platform lateClusterState) {
	server, ca, err := l.land.access(ctx, text(cluster["id"]))
	endpoint := platform.endpoint("api_endpoint")
	switch {
	case err != nil:
		c.add(resourceName(clusterAddress)+".api_endpoint", pending, values(cluster["api_endpoint"], "the credentials' server, "+err.Error()))
	case endpoint == "":
		c.notes = append(c.notes, "the platform reports no cluster endpoint")
	case server != endpoint:
		c.notes = append(c.notes, fmt.Sprintf("the credentials server %s differs from the platform endpoint %s", server, endpoint))
	default:
		have := text(cluster["cluster_ca_certificate"])
		if have != "" && !sharesCA(have, ca) {
			c.add("cluster_ca_certificate", pending, values(caDigest(have), "the CA for credentials server "+server))
		}
	}
}

func (l lateValues) checkClusterData(c *snapshotChecks, cluster map[string]any) {
	address := "data." + resourceName(clusterAddress)
	data := l.current(address)
	for _, name := range []string{"api_endpoint", "cluster_ca_certificate", "node_count", "state"} {
		have, want := data[name], cluster[name]
		v, said := sameValue(have, want, pending)
		if name == "cluster_ca_certificate" {
			if sameCA(text(have), text(want)) {
				v = right
			}
			said = values(caDigest(text(have)), caDigest(text(want)))
		}
		c.add(address+"."+name, v, said)
	}
}

func (l lateValues) checkGroup(ctx context.Context, c *snapshotChecks) {
	l.checkAttributes(ctx, c, "instance_group", groupAddress, "state", "node_pool", "vpc")
	hosts, _, err := l.groupHosts(ctx)
	l.checkHosts(c, resourceName(groupAddress), "instance_group", hosts, err)
	l.checkGroupData(c, hosts)
}

func (l lateValues) checkHosts(c *snapshotChecks, address, kind string, hosts []lateHost, err error) {
	layout := l.layout(kind)
	if err != nil {
		c.add(address+".hosts", pending, values("unreadable", layout))
		return
	}
	counts := make(map[string]int, len(layout))
	for pool := range layout {
		counts[pool] = 0
	}
	for _, host := range hosts {
		counts[host.NodePool]++
		v, said := sameValue(host.State, "running", pending)
		c.add(address+".hosts."+host.ID+stateCheckSuffix, v, said)
		if host.Health.State != "unknown" || kind != "cluster" {
			v, said := sameValue(host.Health.State, "healthy", pending)
			c.add(address+".hosts."+host.ID+".health", v, said)
		}
	}
	v, said := sameValue(counts, layout, pending)
	c.add(address+".hosts per node_pool", v, said)
}

func (l lateValues) checkGroupData(c *snapshotChecks, hosts []lateHost) {
	address := "data." + resourceName("instances.hosts[0]")
	rows, ok := l.current(address)["instances"].([]any)
	have, want := map[string][]string{}, map[string][]string{}
	for _, h := range hosts {
		want[h.ID] = addressesOf([]lateHost{h})
	}
	for _, row := range rows {
		instance := object(row)
		id := text(instance["id"])
		if _, exists := have[id]; exists || id == "" {
			c.add(address+".instances.id", pending, values(id, "one row per host ID"))
		}
		have[id] = instanceAddresses(instance)
	}
	v, said := sameValue(have, want, pending)
	if !ok {
		v, said = pending, values("unreadable", want)
	}
	c.add(address+".instances", v, said)
}

func instanceAddresses(instance map[string]any) []string {
	var addresses []string
	interfaces := array(instance["network_interfaces"])
	for _, network := range interfaces {
		addresses = append(addresses, stringList(object(network)["ip_addresses"])...)
	}
	return slices.Compact(sortedStrings(addresses))
}

func peeringAddress(side string) string {
	return resourceName(fmt.Sprintf("vpc_peering.this[%q]", side))
}

func (l lateValues) checkPeerings(ctx context.Context, c *snapshotChecks) {
	cluster := text(l.current(resourceName(clusterAddress))["vpc"])
	group := text(l.current(resourceName(groupAddress))["vpc"])
	l.checkPeeringSide(ctx, c, peeringSides[0], cluster, group)
	l.checkPeeringSide(ctx, c, peeringSides[1], group, cluster)
}

func (l lateValues) checkPeeringSide(ctx context.Context, c *snapshotChecks, side, local, remote string) {
	address := peeringAddress(side)
	managed := peeringState(l.current(address))
	checkPeeringRecord(c, address, managed, local, remote)
	if configured := text(l.current(address)["vpc"]); configured != "" {
		v, said := peeringVPC(configured, local)
		c.add(address+".vpc", v, said)
	}
	if local == "" || managed.ID == "" {
		c.add(address+".id", pending, values(managed.ID, "a peering ID in "+local))
		return
	}
	platform, err := l.land.peerings(ctx, local)
	if i := slices.IndexFunc(platform, func(p latePeeringRecord) bool { return p.ID == managed.ID }); err != nil || i < 0 {
		c.add(address+".platform.id", pending, values("", managed.ID))
	} else {
		checkPeeringRecord(c, address+".platform", platform[i], local, remote)
	}
	if side == peeringSides[0] {
		l.checkPeeringData(c, managed.ID, remote)
	}
}

func peeringState(values map[string]any) latePeeringRecord {
	local := text(values["local_vpc"])
	if local == "" {
		local = text(values["vpc"])
	}
	return latePeeringRecord{ID: text(values["id"]), LocalVPC: local, RemoteVPC: text(values["remote_vpc"]), State: text(values["state"])}
}

func lastSegment(value string) string {
	value = strings.TrimRight(value, "/")
	return value[strings.LastIndexByte(value, '/')+1:]
}

func checkPeeringRecord(c *snapshotChecks, address string, p latePeeringRecord, local, remote string) {
	v, said := finished(p.State)
	c.add(address+stateCheckSuffix, v, said)
	for _, end := range []struct{ name, have, want string }{
		{"local_vpc", p.LocalVPC, local}, {"remote_vpc", p.RemoteVPC, remote},
	} {
		v, said := peeringVPC(end.have, end.want)
		c.add(address+"."+end.name, v, said)
	}
}

func peeringVPC(have, want string) (verdict, string) {
	if have == "" || want == "" {
		return pending, values(have, want)
	}
	return sameValue(lastSegment(have), lastSegment(want), wrong)
}

func (l lateValues) checkPeeringData(c *snapshotChecks, id, remote string) {
	address := "data." + resourceName("vpc_peerings.cluster[0]")
	peerings := array(l.current(address)["peerings"])
	for _, row := range peerings {
		p := peeringState(object(row))
		if p.ID == id {
			v, said := finished(p.State)
			c.add(address+stateCheckSuffix, v, said)
			v, said = peeringVPC(p.RemoteVPC, remote)
			c.add(address+".remote_vpc", v, said)
			return
		}
	}
	ids := make([]string, 0, len(peerings))
	for _, row := range peerings {
		ids = append(ids, text(object(row)["id"]))
	}
	c.add(address+".peerings.id", pending, values(ids, id))
}
