package realapi

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
)

func (l lateValues) output(ctx context.Context, name string, change outputChange) (verdict, string) {
	before, after := object(change.Before), object(change.After)
	label := "output " + name + " "
	check := map[string]attributeCheck{
		"cluster": l.clusterOutput, "cluster_type": catalogOutput, "kubernetes_api": l.apiOutput,
		"ssh": l.sshOutput, "instance_group": l.hostsOutput, "file_store": l.storeOutput,
		"vpc_peering": l.peeringOutput, "scorecard": l.scorecard,
	}[name]
	if check == nil || !l.final && (!slices.Equal(change.Actions, []string{"update"}) || before == nil || after == nil) {
		return wrong, label + "changed by itself, " + values(change.After, change.Before)
	}
	if after == nil {
		return pending, label + values(after, "an object")
	}
	found, said := check(ctx, before, after)
	return found, label + said
}

func otherThan(before, after map[string]any, keys ...string) string {
	before, after = maps.Clone(before), maps.Clone(after)
	for _, key := range keys {
		delete(before, key)
		delete(after, key)
	}
	if !reflect.DeepEqual(before, after) {
		return values(after, before)
	}
	return ""
}

func (l lateValues) current(address string) map[string]any {
	for _, r := range l.plan.Prior.Values.RootModule.Resources {
		if r.Address == address {
			return r.Values
		}
	}
	return nil
}

const (
	clusterAddress = "kubernetes_cluster.this[0]"
	groupAddress   = "instance_group.this[0]"
	storeAddress   = "file_store.this[0]"
)

func (l lateValues) clusterOutput(ctx context.Context, before, after map[string]any) (verdict, string) {
	if said := otherThan(before, after, "nodes", "vpc", "state"); said != "" {
		return wrong, said
	}
	cluster := l.current(resourceName(clusterAddress))
	found, nodes := sameValue(number(after["nodes"]), number(cluster["node_count"]), pending)
	v, state := finished(text(after["state"]))
	if !l.final && before["state"] == after["state"] {
		v = right
	}
	want, have := text(cluster["vpc"]), text(after["vpc"])
	vpc, _, shape := strings.Cut(have, " on ")
	if have != "" && !shape {
		return wrong, "vpc " + values(have, want+" on its backend")
	}
	vpcVerdict, vpcSaid := sameValue(vpc, want, pending)
	if vpcVerdict != right {
		vpcVerdict, vpcSaid = l.ownVPC("cluster")(ctx, nil, lateObjectValue(cluster, "vpc", vpc))
		if vpcVerdict == right {
			vpcVerdict = pending
		}
	}
	id := right
	idSaid := ""
	if l.final {
		id, idSaid = sameValue(after["id"], cluster["id"], wrong)
	}
	return worst(found, v, vpcVerdict, id), "id " + idSaid + ", nodes " + nodes + ", state " + state + ", vpc " + vpcSaid
}

func lateObjectValue(base map[string]any, name string, value any) map[string]any {
	out := make(map[string]any, len(base)+1)
	maps.Copy(out, base)
	out[name] = value
	return out
}

func catalogOutput(_ context.Context, before, after map[string]any) (verdict, string) {
	was, is := object(before["versions"]), object(after["versions"])
	if said := otherThan(before, after, "versions"); said != "" {
		return wrong, said
	}
	for _, id := range slices.Sorted(maps.Keys(was)) {
		if is[id] != was[id] {
			return wrong, "versions." + id + " " + values(is[id], was[id])
		}
	}
	return right, "versions " + values(is, was)
}

var (
	ncLine  = regexp.MustCompile(`^nc -vz -w 5 (\S+) 22  # (\S+)$`)
	sshLine = regexp.MustCompile(`^ssh -i <your private key> ([^@\s]+)@(\S+)  # (\S+)$`)
)

func reorderedAddresses(fault planFault) bool {
	if fault.output == nil || !slices.Equal(fault.output.Actions, []string{"update"}) {
		return false
	}
	var key string
	var shape *regexp.Regexp
	switch fault.address {
	case "output ssh":
		key, shape = "hosts", sshLine
	case "output kubernetes_api":
		key, shape = "test_the_group", ncLine
	default:
		return false
	}
	before, after := object(fault.output.Before), object(fault.output.After)
	a, b := stringList(before[key]), stringList(after[key])
	if otherThan(before, after, key) != "" || slices.Equal(a, b) || !slices.Equal(sortedStrings(a), sortedStrings(b)) {
		return false
	}
	for i, line := range a {
		if line != b[i] && (!shape.MatchString(line) || !shape.MatchString(b[i])) {
			return false
		}
	}
	return true
}

func (l lateValues) apiOutput(ctx context.Context, before, after map[string]any) (verdict, string) {
	const endpointLabel = "endpoint "
	if said := otherThan(before, after, "endpoint", "test_the_group"); said != "" {
		return wrong, said
	}
	if !slices.Equal(apiInstructions(before["test_the_group"]), apiInstructions(after["test_the_group"])) {
		return wrong, "test_the_group " + values(apiInstructions(after["test_the_group"]), apiInstructions(before["test_the_group"]))
	}
	cluster := l.current(resourceName(clusterAddress))
	endpoint := func(value any) string {
		if value == "not reported yet" {
			return ""
		}
		return text(value)
	}
	platform, err := l.land.cluster(ctx, text(cluster["id"]))
	if err != nil {
		return pending, endpointLabel + values(after["endpoint"], "the cluster's answer")
	}
	want := platform.endpoint("api_endpoint")
	if v, said := checkEndpoint("api_endpoint", endpoint(before["endpoint"]), want); v == wrong {
		return wrong, endpointLabel + said
	}
	v, said := checkEndpoint("api_endpoint", endpoint(after["endpoint"]), want)
	h, hosts := l.hostLines(ctx, after["test_the_group"], ncLine, l.build["security_group"] || l.build == nil)
	return worst(v, h), endpointLabel + said + ", test_the_group " + hosts
}

func apiInstructions(value any) []string {
	return slices.DeleteFunc(stringList(value), ncLine.MatchString)
}

const hostsLabel = "hosts "

func (l lateValues) sshOutput(ctx context.Context, before, after map[string]any) (verdict, string) {
	if said := otherThan(before, after, "hosts"); said != "" {
		return wrong, said
	}
	v, said := l.hostLines(ctx, after["hosts"], sshLine, true)
	return v, hostsLabel + said
}

func (l lateValues) groupHosts(ctx context.Context) ([]lateHost, int, error) {
	group := l.current(resourceName(groupAddress))
	if group == nil {
		return nil, 0, nil
	}
	want := totalPools(l.layout("instance_group"))
	hosts, err := l.land.hosts(ctx, text(group["id"]))
	return hosts, want, err
}

func array(value any) []any {
	if items, ok := value.([]any); ok {
		return items
	}
	return nil
}

func stringList(value any) []string {
	items := array(value)
	list := make([]string, 0, len(items))
	for _, item := range items {
		list = append(list, text(item))
	}
	return list
}

func (l lateValues) hostLines(ctx context.Context, value any, shape *regexp.Regexp, required bool) (verdict, string) {
	hosts, count, err := l.groupHosts(ctx)
	if err != nil {
		return pending, values(value, "the group's host addresses")
	}
	want := map[string][]string{}
	var lines []string
	for _, host := range hosts {
		want[host.Hostname] = nil
		for _, network := range host.Networks {
			want[host.Hostname] = append(want[host.Hostname], network.IPAddresses...)
			for _, address := range network.IPAddresses {
				lines = append(lines, host.Hostname+" "+address)
			}
		}
	}
	users := slices.Sorted(maps.Keys(object(l.plan.Variables["ssh_users"].Value)))
	have, v, said := checkHostLines(stringList(value), shape, users, want, required)
	if v != right {
		return v, said
	}
	if !required {
		return right, values(have, []string{})
	}
	if len(hosts) != count {
		return pending, values(len(hosts), count) + " hosts"
	}
	for _, addresses := range want {
		if len(addresses) == 0 {
			return pending, values(want, "at least one address for each host")
		}
	}
	return sameValue(sortedStrings(have), sortedStrings(lines), pending)
}

func checkHostLines(lines []string, shape *regexp.Regexp, users []string, want map[string][]string, required bool) ([]string, verdict, string) {
	var have []string
	found, said := right, ""
	for _, line := range lines {
		m := shape.FindStringSubmatch(line)
		if m == nil && shape == ncLine && !strings.HasPrefix(line, "nc ") {
			continue
		}
		if m == nil {
			return nil, wrong, values(line, shape.String())
		}
		if shape == sshLine && (len(users) == 0 || m[1] != users[0]) {
			return nil, wrong, values(m[1], users)
		}
		host, ip := m[len(m)-1], m[len(m)-2]
		addresses, known := want[host]
		if !required || !known || len(addresses) > 0 && !slices.Contains(addresses, ip) {
			return nil, wrong, values(host+" "+ip, want)
		}
		if len(addresses) == 0 {
			found, said = pending, values(host+" "+ip, "an address for "+host)
		}
		have = append(have, host+" "+ip)
	}
	return have, found, said
}

func (l lateValues) hostsOutput(ctx context.Context, before, after map[string]any) (verdict, string) {
	if said := otherThan(before, after, "hosts", "state", "vpc"); said != "" {
		return wrong, said
	}
	hosts, want, err := l.groupHosts(ctx)
	lines := stringList(after["hosts"])
	if err != nil || len(lines) != want || len(hosts) != want {
		return pending, hostsLabel + values(lines, fmt.Sprintf("%d hosts", want))
	}
	found, said := hostStatuses(lines, hosts)
	if l.final || after["state"] != before["state"] {
		v, state := finished(text(after["state"]))
		found, said = worst(found, v), said+", state "+state
	}
	group := l.current(resourceName(groupAddress))
	if l.final && after["id"] != group["id"] {
		return wrong, "id " + values(after["id"], group["id"])
	}
	if after["vpc"] != before["vpc"] || l.final && after["vpc"] != group["vpc"] {
		v, vpc := l.ownVPC("instance_group")(ctx, before, lateObjectValue(group, "vpc", after["vpc"]))
		found, said = worst(found, v), said+", vpc "+vpc
	}
	return found, hostsLabel + said
}

func hostStatuses(lines []string, hosts []lateHost) (verdict, string) {
	var want []string
	for _, host := range hosts {
		want = append(want, host.Hostname+": running, healthy")
	}
	for _, line := range lines {
		name, _, _ := strings.Cut(line, ": ")
		if !slices.ContainsFunc(hosts, func(h lateHost) bool { return h.Hostname == name }) {
			return wrong, values(lines, want)
		}
	}
	return sameValue(sortedStrings(lines), sortedStrings(want), pending)
}

func (l lateValues) storeOutput(_ context.Context, before, after map[string]any) (verdict, string) {
	if said := otherThan(before, after, "state", "mount", "grants"); said != "" {
		return wrong, said
	}
	found, said := finished(text(after["state"]))
	mount, grants := text(after["mount"]), object(after["grants"])
	wantMount, _, _ := strings.Cut(text(before["mount"]), ", at ")
	wantGrants := object(before["grants"])
	if store := l.current(resourceName(storeAddress)); store != nil {
		target := object(store["preferred_export_location"])
		wantMount = text(target["server"]) + ":" + text(target["path"])
		wantGrants = object(store["consumers"])
	}
	_, wasSuffix, _ := strings.Cut(text(before["mount"]), ", at ")
	_, suffix, _ := strings.Cut(mount, ", at ")
	if wasSuffix != "" && suffix != "" && wasSuffix != suffix {
		return wrong, "mount path " + values(suffix, wasSuffix)
	}
	v, check := storeMount(mount, wantMount)
	g, grant := grantStates(grants, wantGrants)
	return worst(found, v, g), "state " + said + ", mount " + check + ", grants " + grant
}

func storeMount(mount, want string) (verdict, string) {
	have, _, _ := strings.Cut(mount, ", at ")
	switch {
	case have == "":
		return pending, values(have, want)
	case want == "":
		return right, values(have, "a mount target")
	default:
		return sameValue(have, want, wrong)
	}
}

func grantStates(have, want map[string]any) (verdict, string) {
	for name := range have {
		if _, ok := want[name]; !ok {
			return wrong, values(have, slices.Sorted(maps.Keys(want)))
		}
	}
	active := map[string]any{}
	for name := range want {
		active[name] = "active"
	}
	return sameValue(have, active, pending)
}

func (l lateValues) peeringOutput(_ context.Context, before, after map[string]any) (verdict, string) {
	const activePeeringSuffix = ", active"
	want := map[string]any{}
	if l.final {
		for _, side := range peeringSides {
			peering := l.current(peeringAddress(side))
			want[text(peering["id"])] = side + activePeeringSuffix
		}
	} else {
		for id, value := range before {
			side, _, _ := strings.Cut(text(value), ", ")
			want[id] = side + activePeeringSuffix
		}
	}
	for id, value := range after {
		side, _, _ := strings.Cut(text(value), ", ")
		if want[id] != side+activePeeringSuffix {
			return wrong, values(after, want)
		}
	}
	return sameValue(after, want, pending)
}

var hostsReady = regexp.MustCompile(`, active, (\d+) of (\d+) hosts ready$`)

func (l lateValues) scorecard(ctx context.Context, before, after map[string]any) (verdict, string) {
	lines := []string{"quota", "cluster", "control plane", "instance group", "file store", "vpc peering"}
	if said := otherThan(before, after, lines...); said != "" {
		return wrong, said
	}
	found := right
	var why []string
	for _, line := range lines {
		if !l.final && reflect.DeepEqual(before[line], after[line]) {
			continue
		}
		v, said := l.scorecardLine(ctx, line, text(before[line]), text(after[line]))
		found, why = worst(found, v), append(why, line+" "+said)
	}
	return found, strings.Join(why, ", ")
}

func (l lateValues) scorecardLine(ctx context.Context, line, before, have string) (verdict, string) {
	switch line {
	case "quota":
		return l.scorecardQuota(have)
	case "cluster":
		return l.scorecardCluster(before, have)
	case "control plane":
		if l.final && !l.build["cluster"] {
			return sameValue(have, "no cluster. build.cluster is off", wrong)
		}
		return l.scorecardControlPlane(ctx, have)
	case "instance group":
		if l.final && !l.build["instance_group"] {
			return sameValue(have, "off. build.instance_group, needs a free host per pool", wrong)
		}
		return l.scorecardHosts(have)
	case "file store":
		if l.final && !l.build["file_store"] {
			return sameValue(have, "off. build.file_store, needs a share type in the region", wrong)
		}
		if strings.HasSuffix(have, ", active, settled") {
			return right, values(have, "active, settled")
		}
		return pending, values(have, "active, settled")
	default:
		return l.scorecardPeering(have)
	}
}

// scorecardControlPlane expects a state only from a hosted control plane. The
// platform reports none for one on the cluster's own servers.
func (l lateValues) scorecardControlPlane(ctx context.Context, have string) (verdict, string) {
	platform, err := l.land.cluster(ctx, text(l.current(resourceName(clusterAddress))["id"]))
	switch {
	case err != nil:
		return pending, values(have, "the cluster's answer")
	case platform.ControlPlane.Hosted == nil:
		return sameValue(have, "not reported", pending)
	default:
		return sameValue(have, "ready", pending)
	}
}

func (l lateValues) scorecardQuota(have string) (verdict, string) {
	said := values(have, "a readable quota")
	if have == "within every limit" || strings.HasPrefix(have, "over on ") ||
		have == "not read. quota_checks is false" && l.plan.Variables["quota_checks"].Value == false {
		return right, said
	}
	return pending, said
}

func (l lateValues) scorecardCluster(before, have string) (verdict, string) {
	if l.final && !l.build["cluster"] {
		return sameValue(have, "off. build.cluster = false, for a run of the hosts alone", wrong)
	}
	parts := strings.SplitN(before, ", ", 3)
	if len(parts) != 3 {
		return wrong, values(have, before)
	}
	want := parts[0] + ", active, " + parts[2]
	next := strings.SplitN(have, ", ", 3)
	if l.final {
		parts[0] = "made " + text(l.current(resourceName(clusterAddress))["id"])
		want = parts[0] + ", active, " + parts[2]
	}
	if len(next) != 3 || next[0] != parts[0] || next[2] != parts[2] {
		return wrong, values(have, want)
	}
	return sameValue(have, want, pending)
}

func (l lateValues) scorecardHosts(have string) (verdict, string) {
	match := hostsReady.FindStringSubmatch(have)
	want := "active, all hosts ready"
	if l.final {
		n := totalPools(l.layout("instance_group"))
		want = fmt.Sprintf("made %s, active, %d of %d hosts ready", l.current(resourceName(groupAddress))["id"], n, n)
		return sameValue(have, want, pending)
	}
	if match == nil || match[1] != match[2] {
		return pending, values(have, want)
	}
	return right, values(have, want)
}

func (l lateValues) scorecardPeering(have string) (verdict, string) {
	if l.final && !l.build["vpc_peering"] {
		return sameValue(have, "off. build.vpc_peering, needs build.instance_group", wrong)
	}
	want := "both sides declared, active and active, the cluster's side active"
	if have == want || !l.final && have == "both sides declared, active and active" {
		return right, values(have, want)
	}
	return pending, values(have, want)
}
