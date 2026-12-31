package realapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const lateServer, lateCA = "https://api.example:6443", "-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n"

// lateLandscape is a platform with one cluster (one control plane, one
// worker), one host group of the same two pools, and their file store.
func lateLandscape() *lateReads {
	host := func(name, group string, addresses ...string) lateHost {
		h := lateHost{ID: name, Hostname: name, State: "running", InstanceGroupID: group, NodePool: "workers"}
		h.Health.State = "healthy"
		if name == "h1" {
			h.NodePool = "cp"
		}
		for _, address := range addresses {
			h.Networks = append(h.Networks, struct {
				IPAddresses []string `json:"ipAddresses"`
			}{[]string{address}})
		}
		return h
	}
	one := int32(1)
	return &lateReads{
		pools: []k0rdent.ClusterTypeNodePool{
			{Id: "cp", Role: k0rdent.NodePoolRoleControlPlane, NodeCountMin: &one},
			{Id: "workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMin: &one},
		},
		hostPool: "workers",
		cluster: func(context.Context, string) (lateClusterState, error) {
			cluster := lateClusterState{UID: "uid-c", State: "active", NodeCount: new(int64(2)), NodePools: []latePool{{"cp", 1}, {"workers", 1}}}
			cluster.ControlPlane.Endpoint = &k0rdent.ClusterEndpoint{Url: new(lateServer), CaCertificate: new(lateCA)}
			return cluster, nil
		},
		ownedVPCs: func(_ context.Context, kind, _ string) ([]string, error) {
			if kind == "cluster" {
				return []string{"vpc-c-next", "vpc-c"}, nil
			}
			return []string{"vpc-g"}, nil
		},
		clusterHosts: func(context.Context, string) ([]lateHost, error) {
			hosts := []lateHost{host("h1", "", "10.0.0.3"), host("h2", "", "10.0.0.4")}
			hosts[0].Health.State = "unknown"
			return hosts, nil
		},
		peerings: func(_ context.Context, vpc string) ([]latePeeringRecord, error) {
			if vpc == "vpc-c" {
				return []latePeeringRecord{{ID: "p-c", LocalVPC: "/networking/vpcs/vpc-c", RemoteVPC: "vpc-g", State: "active"}}, nil
			}
			return []latePeeringRecord{{ID: "p-g", LocalVPC: "vpc-g", RemoteVPC: "vpc-c", State: "active"}}, nil
		},
		access: func(context.Context, string) (string, string, error) { return lateServer, lateCA, nil },
		vpcOwner: func(_ context.Context, id string) (string, string, error) {
			owners := map[string][2]string{"vpc-c": {"cluster", "uid-c"}, "vpc-g": {"instance_group", "uid-g"}}
			return owners[id][0], owners[id][1], nil
		},
		store: func(context.Context, string) (lateStore, error) {
			return lateStore{Etag: "2", Exports: []k0rdent.ExportLocation{
				{Server: new("10.0.0.9"), Path: new("/a"), Preferred: new(true)},
			}}, nil
		},
		hosts: func(_ context.Context, group string) ([]lateHost, error) {
			return []lateHost{host("h1", group, "10.0.0.1", "10.1.0.1"), host("h2", group, "10.0.0.2")}, nil
		},
	}
}

func lateObject(attributes map[string]any, change map[string]any) map[string]any {
	object := maps.Clone(attributes)
	maps.Copy(object, change)
	return object
}

type attrs = map[string]any

var (
	lateCluster = attrs{"id": "c", "uid": "uid-c", "vpc": "vpc-c", "api_endpoint": lateServer, "cluster_ca_certificate": lateCA,
		"node_count": 2.0, "node_pool": attrs{"workers": attrs{"node_count": 1.0, "labels": attrs{"a": "b"}}}, "tags": attrs{}}
	lateGroup   = attrs{"id": "g", "uid": "uid-g", "vpc": "vpc-g", "node_pool": attrs{"workers": attrs{"size": 1.0}}}
	lateStoreIs = attrs{"id": "s", "uid": "uid-s", "state": "active", "etag": "2", "capacity_gib": 10.0,
		"consumers":                 attrs{"g": attrs{"type": "instanceGroup"}},
		"consumer_status":           attrs{"g": attrs{"state": "active", "resolved_addresses": []any{"10.0.0.1", "10.0.0.2"}}},
		"export_locations":          []any{attrs{"server": "10.0.0.9", "path": "/a"}},
		"preferred_export_location": attrs{"server": "10.0.0.9", "path": "/a"}}
	latePeering = attrs{"id": "p", "state": "active", "vpc": "vpc-c"}
)

func driftOf(resource string, before, after attrs) plannedResource {
	r := plannedResource{Address: resourceName(resource) + ".this[0]", Type: resourceName(resource)}
	r.Change.Actions, r.Change.Before, r.Change.After = []string{"update"}, before, after
	return r
}

// A late value has to be the right one, whichever attribute it's in.
func TestLateDriftHasToBeRight(t *testing.T) {
	grant := func(state string, addresses ...any) attrs {
		return attrs{"consumer_status": attrs{"g": attrs{"state": state, "resolved_addresses": addresses}}}
	}
	pool := func(n float64) attrs {
		return attrs{"node_pool": attrs{"workers": attrs{"node_count": n, "labels": attrs{"a": "b"}}}}
	}
	for _, tc := range []struct {
		name, resource string
		object         attrs
		before, after  attrs // changes to the object on each side
		want           verdict
	}{
		{"endpoint", "kubernetes_cluster", lateCluster, attrs{"api_endpoint": nil}, nil, right},
		{"another cluster's endpoint", "kubernetes_cluster", lateCluster, attrs{"api_endpoint": nil}, attrs{"api_endpoint": "https://other"}, wrong},
		{"endpoint rolls over", "kubernetes_cluster", lateCluster, attrs{"api_endpoint": "https://old"}, nil, wrong},
		{"endpoint goes", "kubernetes_cluster", lateCluster, nil, attrs{"api_endpoint": nil}, pending},
		{"CA", "kubernetes_cluster", lateCluster, attrs{"cluster_ca_certificate": nil}, nil, right},
		{"another CA", "kubernetes_cluster", lateCluster, attrs{"cluster_ca_certificate": nil}, attrs{"cluster_ca_certificate": "other"}, wrong},
		{"previous CA belonged elsewhere", "kubernetes_cluster", lateCluster, attrs{"cluster_ca_certificate": "foreign CA"}, nil, wrong},
		{"cluster VPC", "kubernetes_cluster", lateCluster, attrs{"vpc": nil}, nil, right},
		{"the group's VPC on the cluster", "kubernetes_cluster", lateCluster, attrs{"vpc": nil}, attrs{"vpc": "vpc-g"}, wrong},
		{"previous VPC belonged elsewhere", "kubernetes_cluster", lateCluster, attrs{"vpc": "vpc-g"}, nil, wrong},
		{"another VPC of this cluster", "kubernetes_cluster", lateCluster, nil, attrs{"vpc": "vpc-c-next"}, pending},
		{"VPC goes", "kubernetes_cluster", lateCluster, nil, attrs{"vpc": ""}, pending},
		{"the cluster's second VPC", "kubernetes_cluster", lateCluster, attrs{"vpc": nil}, attrs{"vpc": "vpc-c-next"}, pending},
		{"group VPC", "instance_group", lateGroup, attrs{"vpc": ""}, nil, right},
		{"the cluster's VPC on the group", "instance_group", lateGroup, attrs{"vpc": ""}, attrs{"vpc": "vpc-c"}, wrong},
		{"total reaches the layout", "kubernetes_cluster", lateCluster, attrs{"node_count": 1.0}, nil, right},
		{"total still short", "kubernetes_cluster", lateCluster, nil, attrs{"node_count": 1.0}, pending},
		{"control plane counted twice", "kubernetes_cluster", lateCluster, nil, attrs{"node_count": 3.0}, pending},
		{"worker not there yet", "kubernetes_cluster", lateCluster, nil, pool(0), pending},
		{"a worker too many", "kubernetes_cluster", lateCluster, nil, pool(2), pending},
		{"worker reaches its layout", "kubernetes_cluster", lateCluster, pool(0), nil, right},
		{"cluster deleting", "kubernetes_cluster", lateCluster, attrs{"state": "active"}, attrs{"state": "deleting"}, pending},
		{"group failed", "instance_group", lateGroup, attrs{"state": "active"}, attrs{"state": "failed"}, pending},
		{"pool label", "kubernetes_cluster", lateCluster, nil, attrs{"node_pool": attrs{"workers": attrs{"node_count": 0.0, "labels": attrs{}}}}, wrong},
		{"host not there yet", "instance_group", lateGroup, nil, attrs{"node_pool": attrs{"workers": attrs{"size": 0.0}}}, pending},
		{"host too many", "instance_group", lateGroup, nil, attrs{"node_pool": attrs{"workers": attrs{"size": 2.0}}}, pending},
		{"UID", "kubernetes_cluster", lateCluster, attrs{"uid": nil}, nil, wrong},
		{"tag beside a right endpoint", "kubernetes_cluster", lateCluster, attrs{"api_endpoint": nil}, attrs{"tags": attrs{"x": "y"}}, wrong},
		{"peering connects", "vpc_peering", latePeering, attrs{"state": "creating"}, nil, right},
		{"peering creating", "vpc_peering", latePeering, attrs{"state": ""}, attrs{"state": "creating"}, pending},
		{"peering failed", "vpc_peering", latePeering, nil, attrs{"state": "failed"}, pending},
		{"store failed", "file_store", lateStoreIs, nil, attrs{"state": "failed"}, pending},
		{"etag", "file_store", lateStoreIs, attrs{"etag": "1"}, nil, right},
		{"stale etag", "file_store", lateStoreIs, attrs{"etag": "0"}, attrs{"etag": "1"}, pending},
		{"grant", "file_store", lateStoreIs, grant("creating"), nil, right},
		{"grant creating", "file_store", lateStoreIs, grant("creating"), grant("creating", "10.0.0.1"), pending},
		{"grant without addresses", "file_store", lateStoreIs, grant("creating"), grant("active"), pending},
		{"grant failed", "file_store", lateStoreIs, nil, grant("failed", "10.0.0.1"), pending},
		{"grant gone", "file_store", lateStoreIs, nil, attrs{"consumer_status": attrs{}}, pending},
		{"grant to a foreign host", "file_store", lateStoreIs, grant("creating"), grant("active", "10.9.9.9"), wrong},
		{"export", "file_store", lateStoreIs, attrs{"export_locations": nil, "preferred_export_location": nil}, nil, right},
		{"export dropped", "file_store", lateStoreIs, nil, attrs{"export_locations": []any{}}, pending},
		{"wrong mount target", "file_store", lateStoreIs, nil, attrs{"preferred_export_location": attrs{"server": "10.0.0.8", "path": "/a"}}, wrong},
		{"capacity", "file_store", lateStoreIs, attrs{"capacity_gib": 1.0}, nil, wrong},
		{"network tags", "network", attrs{"id": "n"}, nil, attrs{"tags": "x"}, wrong},
	} {
		r := driftOf(tc.resource, lateObject(tc.object, tc.before), lateObject(tc.object, tc.after))
		if got, said := (lateValues{land: lateLandscape()}).drift(t.Context(), r); got != tc.want {
			t.Errorf("%s: verdict %d, want %d: %s", tc.name, got, tc.want, said)
		}
	}
	gone := driftOf("kubernetes_cluster", lateCluster, nil)
	gone.Change.Actions = []string{"delete"}
	if got, _ := (lateValues{land: lateLandscape()}).drift(t.Context(), gone); got != wrong {
		t.Error("a deleted cluster counts as a late value")
	}
}

func TestLateOutputsHaveToBeRight(t *testing.T) {
	line := func(host, address string) any { return "nc -vz -w 5 " + address + " 22  # " + host }
	ssh := func(host, address string) any { return "ssh -i <your private key> ops@" + address + "  # " + host }
	lines := []any{line("h1", "10.0.0.1"), line("h1", "10.1.0.1"), line("h2", "10.0.0.2")}
	reordered := []any{lines[1], lines[0], lines[2]}
	hosts := attrs{"hosts": []any{"h1: running, healthy", "h2: running, healthy"}, "id": "g"}
	store := attrs{"id": "s", "state": "active", "mount": "10.0.0.9:/a", "grants": attrs{"g": "active"}}
	score := attrs{"quota": "within every limit", "control plane": "not reported", "instance group": "made g, active, 2 of 2 hosts ready",
		"file store": "made s, active, settled", "vpc peering": "both sides declared, active and active", "cluster": "made c"}
	api := attrs{"endpoint": lateServer, "filtered": "No.", "test_the_group": lines}
	for _, tc := range []struct {
		name, output  string
		object        attrs
		before, after attrs
		want          verdict
	}{
		{"hosts arrive", "ssh", attrs{"cluster": "x"}, attrs{"hosts": []any{}}, attrs{"hosts": []any{ssh("h1", "10.0.0.1"), ssh("h1", "10.1.0.1"), ssh("h2", "10.0.0.2")}}, right},
		{"hosts lost", "ssh", attrs{"cluster": "x"}, attrs{"hosts": []any{ssh("h1", "10.0.0.1")}}, attrs{"hosts": []any{}}, pending},
		{"interfaces in another order", "kubernetes_api", api, nil, attrs{"test_the_group": reordered}, right},
		{"an address of nobody", "kubernetes_api", api, nil, attrs{"test_the_group": []any{lines[0], lines[1], line("h2", "10.9.9.9")}}, wrong},
		{"endpoint arrives", "kubernetes_api", api, attrs{"endpoint": "not reported yet"}, nil, right},
		{"endpoint of another cluster", "kubernetes_api", api, attrs{"endpoint": "not reported yet"}, attrs{"endpoint": "https://other"}, wrong},
		{"endpoint lost", "kubernetes_api", api, nil, attrs{"endpoint": "not reported yet"}, pending},
		{"host gets healthy", "instance_group", hosts, attrs{"hosts": []any{"h1: running, unknown", "h2: running, healthy"}}, nil, right},
		{"host not healthy yet", "instance_group", hosts, nil, attrs{"hosts": []any{"h1: running, unknown", "h2: running, healthy"}}, pending},
		{"host missing", "instance_group", hosts, nil, attrs{"hosts": []any{"h1: running, healthy"}}, pending},
		{"host leaving", "instance_group", hosts, nil, attrs{"hosts": []any{"h1: deleting, healthy", "h2: running, healthy"}}, pending},
		{"another group", "instance_group", hosts, nil, attrs{"id": "x"}, wrong},
		{"cluster count", "cluster", attrs{"nodes": 2.0, "vpc": "vpc-c on nico"}, attrs{"nodes": 1.0}, nil, right},
		{"cluster count isn't the cluster's", "cluster", attrs{"nodes": 2.0, "vpc": "vpc-c on nico"}, nil, attrs{"nodes": 3.0}, pending},
		{"catalog grows", "cluster_type", attrs{"in_use": "version 1", "versions": attrs{"a": "1", "b": "2"}}, attrs{"versions": attrs{"a": "1"}}, nil, right},
		{"catalog shrinks", "cluster_type", attrs{"in_use": "version 1", "versions": attrs{"a": "1"}}, attrs{"versions": attrs{"a": "1", "b": "2"}}, nil, wrong},
		{"another version in use", "cluster_type", attrs{"in_use": "version 1", "versions": attrs{"a": "1"}}, nil, attrs{"in_use": "version 2"}, wrong},
		{"grant arrives", "file_store", store, attrs{"grants": attrs{"g": "creating"}}, nil, right},
		{"grant lost", "file_store", store, nil, attrs{"grants": attrs{}}, pending},
		{"mount target changes", "file_store", store, nil, attrs{"mount": "10.0.0.8:/a"}, wrong},
		{"peering connects", "vpc_peering", attrs{"p": "a, active"}, attrs{"p": "a, creating"}, nil, right},
		{"peering fails", "vpc_peering", attrs{"p": "a, active"}, nil, attrs{"p": "a, failed"}, pending},
		{"hosts get ready", "scorecard", score, attrs{"instance group": "made g, active, 1 of 2 hosts ready"}, nil, right},
		{"hosts not ready", "scorecard", score, nil, attrs{"instance group": "made g, active, 1 of 2 hosts ready"}, pending},
		{"another tenant's quota", "scorecard", score, nil, attrs{"quota": "over on gpu in the organization"}, right},
		{"group still creating", "scorecard", score, nil, attrs{"instance group": "made g, creating, 1 of 2 hosts ready"}, pending},
		{"quota unreadable", "scorecard", score, nil, attrs{"quota": "unreadable"}, pending},
		{"control plane degraded", "scorecard", score, nil, attrs{"control plane": "degraded"}, pending},
		{"configuration line", "scorecard", score, nil, attrs{"cluster": "off"}, wrong},
		{"effective groups lost", "filtering", attrs{"effective": attrs{"a": 1.0}}, nil, attrs{"effective": attrs{}}, wrong},
		{"subnet", "network", attrs{"network": "a"}, nil, attrs{"network": "b"}, wrong},
	} {
		late := lateValues{land: lateLandscape()}
		raw, err := json.Marshal(attrs{"variables": attrs{"ssh_users": attrs{"value": attrs{"ops": attrs{}}}}, "prior_state": attrs{"values": attrs{"root_module": attrs{"resources": []any{
			attrs{"address": resourceName(clusterAddress), "mode": "managed", "values": lateCluster},
			attrs{"address": resourceName(groupAddress), "mode": "managed", "values": lateGroup}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if late.plan, err = readSavedPlan(raw); err != nil {
			t.Fatal(err)
		}
		change := outputChange{Actions: []string{"update"}, Before: lateObject(tc.object, tc.before), After: lateObject(tc.object, tc.after)}
		if got, said := late.output(t.Context(), tc.output, change); got != tc.want {
			t.Errorf("%s: verdict %d, want %d: %s", tc.name, got, tc.want, said)
		}
	}
}

// restPlan is a plan with a passing check and the given drift.
func restPlan(t *testing.T, drift ...plannedResource) string {
	t.Helper()
	return restPlanFor(t, nil, drift...)
}

func restPlanFor(t *testing.T, build map[string]bool, drift ...plannedResource) string {
	t.Helper()
	changed := []any{}
	for _, r := range drift {
		changed = append(changed, attrs{"address": r.Address, "type": r.Type, "mode": "managed",
			"change": attrs{"actions": r.Change.Actions, "before": r.Change.Before, "after": r.Change.After}})
	}
	want, checks, resources := expected(build), []any{}, []any{}
	for _, name := range want.checks {
		address := attrs{"to_display": name}
		checks = append(checks, attrs{"address": address, "status": "pass", "instances": []any{attrs{"address": address, "status": "pass"}}})
	}
	for _, address := range want.resources {
		resources = append(resources, attrs{"address": address, "mode": "managed", "change": attrs{"actions": []any{"no-op"}}})
	}
	outputs := attrs{
		"ssh": attrs{"actions": []string{"no-op"}, "after": attrs{"hosts": []any{}}},
		"scorecard": attrs{"actions": []string{"no-op"}, "after": attrs{
			"quota": "within every limit", "cluster": "off. build.cluster = false, for a run of the hosts alone",
			"control plane": "no cluster. build.cluster is off", "instance group": "off. build.instance_group, needs a free host per pool",
			"file store": "off. build.file_store, needs a share type in the region", "vpc peering": "off. build.vpc_peering, needs build.instance_group",
		}},
	}
	raw, err := json.Marshal(attrs{"complete": true, "resource_drift": changed, "checks": checks,
		"resource_changes": resources, "output_changes": outputs,
		"prior_state": attrs{"values": attrs{"root_module": attrs{"resources": []any{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// restWithStub runs applyAndReplan with a Terraform that shows one plan after
// the other. The last one repeats. A refresh plan shows what the plan before
// it showed.
func restWithStub(t *testing.T, plans ...string) (string, error) {
	t.Helper()
	return restWithConfig(t, &hwRun{land: lateLandscape()}, nil, "", "", plans...)
}

func restWithConfig(t *testing.T, hw *hwRun, build map[string]bool, beforePlan, refresh string, plans ...string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	for i, plan := range plans {
		write(t, filepath.Join(dir, fmt.Sprintf("plan%d.json", i+1)), plan)
	}
	write(t, filepath.Join(dir, "n"), "0")
	if refresh != "" {
		write(t, filepath.Join(dir, "refresh.json"), refresh)
	}
	script := fmt.Sprintf(`case "$*" in
plan*-out=planned.tfplan*) ;;
show*planned.tfplan) echo '{"format_version":"1.2"}' ;;
*-refresh-only*) [ ! -f refresh-error ] || { cat refresh-error; exit 1; } ;;
show*refresh.tfplan) if [ -f refresh.json ]; then cat refresh.json; else cat plan$(cat n).json; fi ;;
plan*) n=$(($(cat n) + 1)); [ $n -gt %d ] || echo $n > n; %s ;;
apply*refresh.tfplan) echo taken-in >> calls ;;
show*) cat plan$(cat n).json ;;
esac
exit 0`, len(plans), beforePlan)
	var out bytes.Buffer
	o := newOutput(&out, &out)
	r := &tfRun{o: o, dir: filepath.Join(dir, "real"), results: filepath.Join(dir, "results"), bin: testTerraformCLI(t, stub(t, t.TempDir(), "tf", script))}
	if err := privateDir(r.dir); err != nil {
		t.Fatal(err)
	}
	err := walkthroughRun{runner: r, mode: hwReal, hw: hw, build: build}.applyAndReplan(t.Context(), "rest", dir)
	return readText(filepath.Join(dir, "calls")) + readText(r.results) + out.String(), err
}

func TestRestWaitsForOneQuietPlan(t *testing.T) {
	t.Setenv(settleVariable, "60")
	endpoint := driftOf("kubernetes_cluster", lateObject(lateCluster, attrs{"api_endpoint": nil}), lateCluster)
	short := driftOf("kubernetes_cluster", lateCluster, lateObject(lateCluster, attrs{"node_count": 1.0}))
	uid := driftOf("kubernetes_cluster", lateCluster, lateObject(lateCluster, attrs{"uid": "other"}))
	for _, tc := range []struct {
		name        string
		plans       []string
		takenIn     int
		pass        bool
		wantFailure string
	}{
		{"quiet at once", []string{restPlan(t)}, 0, true, ""},
		{"late value, then quiet", []string{restPlan(t, endpoint), restPlan(t)}, 1, true, ""},
		{"value still short, then quiet", []string{restPlan(t, short), restPlan(t)}, 0, true, ""},
		// Terraform exits 0 on each of these.
		{"unexpected drift isn't lost when the next plan is quiet", []string{restPlan(t, uid), restPlan(t)}, 0, false, "uid changed by itself"},
		{"wrong value beside a late one", []string{restPlan(t, endpoint, uid), restPlan(t)}, 0, false, "uid changed by itself"},
		{"no checks", []string{`{"complete":true}`}, 0, false, "has no check results"},
		{"a check is missing", []string{strings.ReplaceAll(restPlan(t), "output.cluster", "output.other")}, 0, false, "output.cluster"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			said, err := restWithStub(t, tc.plans...)
			if (err == nil) != tc.pass || strings.Count(said, "taken-in") != tc.takenIn || !strings.Contains(said, tc.wantFailure) ||
				strings.Contains(said, "PASS  real/rest-replan ") != tc.pass {
				t.Errorf("error %v, results:\n%s", err, said)
			}
		})
	}
	t.Setenv(settleVariable, "1")
	if said, err := restWithStub(t, restPlan(t, short)); err == nil || !strings.Contains(said, "still not settled") {
		t.Errorf("a value that never arrives: %v\n%s", err, said)
	}
}

// TestLateCapacityWaits checks that the runner waits for both the host count
// and the plan to settle when a short count causes the plan to propose growth.
func TestLateCapacityWaits(t *testing.T) {
	short := driftOf("instance_group", lateGroup, lateObject(lateGroup, attrs{"node_pool": attrs{"workers": attrs{"size": 0.0}}}))
	w := walkthroughRun{mode: hwReal, runner: &tfRun{}, hw: &hwRun{land: lateLandscape()}}
	update := planFault{address: short.Address, said: "plans update", update: true}
	if got, why := w.lateFaults(t.Context(), savedPlan{}, []planFault{{address: short.Address, drift: &short}, update}); got != pending {
		t.Errorf("verdict %d: %v", got, why)
	}
	if got, _ := w.lateFaults(t.Context(), savedPlan{}, []planFault{update}); got != wrong {
		t.Error("an update without late capacity counts as pending")
	}
	configure := driftOf("instance_group", short.Change.After, lateObject(lateGroup, attrs{"tags": attrs{"unexpected": "change"}}))
	if got, _ := w.lateFaults(t.Context(), savedPlan{Resources: []plannedResource{configure}}, []planFault{
		{address: short.Address, drift: &short}, update,
	}); got != wrong {
		t.Error("an unrelated configured change was hidden by late capacity")
	}
	w.mode = hwFake
	if got, _ := w.lateFaults(t.Context(), savedPlan{}, []planFault{{address: short.Address, drift: &short}}); got != wrong {
		t.Error("the fake side waits for late values")
	}
}

func TestUnreadableSecondReadWaits(t *testing.T) {
	land := lateLandscape()
	land.cluster = func(context.Context, string) (lateClusterState, error) { return lateClusterState{}, errors.New("404") }
	r := driftOf("kubernetes_cluster", lateObject(lateCluster, attrs{"api_endpoint": nil}), lateCluster)
	if got, _ := (lateValues{land: land}).drift(t.Context(), r); got != pending {
		t.Errorf("verdict %d for an endpoint nothing can confirm yet", got)
	}
}

func TestClusterAccessReadsServerAndCA(t *testing.T) {
	config := "clusters:\n- name: c\n  cluster:\n    server: https://a:6443\n    certificate-authority-data: Q0E=\nusers:\n- name: u\n  user:\n    token: not-a-real-token\n"
	server, ca, err := clusterAccess([]byte(config))
	if err != nil || server != "https://a:6443" || ca != "CA" {
		t.Errorf("got %q %q %v", server, ca, err)
	}
	for _, broken := range []string{"", "clusters: []", strings.Replace(config, "Q0E=", "%%", 1)} {
		if _, _, err := clusterAccess([]byte(broken)); err == nil || strings.Contains(err.Error(), "not-a-real-token") {
			t.Errorf("a broken file gave %v", err)
		}
	}
}

func TestRestRequiresEachCheckInstance(t *testing.T) {
	w := walkthroughRun{build: map[string]bool{"network": true}}
	plan, err := readSavedPlan([]byte(`{"checks":[{"address":{"to_display":"k0rdent_subnet.this"},"status":"pass","instances":[{"address":{"to_display":"k0rdent_subnet.this[\"nodes\"]"},"status":"pass"},{"address":{"to_display":"k0rdent_subnet.this[\"nodes\"]"},"status":"pass"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range expected(w.build).resources {
		r := plannedResource{Address: address}
		r.Change.Actions = []string{"no-op"}
		plan.Resources = append(plan.Resources, r)
	}
	missing := w.missingFromPlan(plan)
	if !slices.Contains(missing, `k0rdent_subnet.this["storage"]`) {
		t.Errorf("missing storage check was hidden by a duplicate passing check: %v", missing)
	}
}

func TestRestFailedPlansAndDeadline(t *testing.T) {
	t.Setenv(settleVariable, "10")
	for _, log := range []string{
		"Error: Could not read quota with data.k0rdent_project_quota.this[0], The platform answered 429",
		`Error: VPC not found, in output "cluster": not in the list of VPCs`,
	} {
		script := "if [ $n -eq 1 ]; then printf '%s\n' '" + log + "'; exit 1; fi"
		if said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, nil, script, "", "unreadable", restPlan(t)); err != nil || !strings.Contains(said, "plan 2 is quiet") {
			t.Errorf("temporary error %q: %v\n%s", log, err, said)
		}
	}
	t.Setenv(settleVariable, "1")
	t.Setenv(killGraceVariable, "0")
	t.Setenv(commandLimitVariable, "60")
	start := time.Now()
	if said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, nil, "while :; do :; done", "", restPlan(t)); err == nil || time.Since(start) > 30*time.Second || !strings.Contains(said, "still not settled") || strings.Contains(said, "PASS  real/rest-replan ") {
		t.Errorf("hanging plan: %v\n%s", err, said)
	}
}

func TestRestRefreshRequiresChecksBeforeApply(t *testing.T) {
	t.Setenv(settleVariable, "10")
	endpoint := driftOf("kubernetes_cluster", lateObject(lateCluster, attrs{"api_endpoint": nil}), lateCluster)
	ordinary := restPlan(t, endpoint)
	var refresh attrs
	if err := json.Unmarshal([]byte(ordinary), &refresh); err != nil {
		t.Fatal(err)
	}
	delete(refresh, "resource_changes")
	refreshPlan := restJSON(t, refresh)
	said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, nil, "", refreshPlan, ordinary, restPlan(t))
	if err != nil || !strings.Contains(said, "taken-in") {
		t.Errorf("refresh without resource changes: %v\n%s", err, said)
	}
	refreshPlan = strings.ReplaceAll(refreshPlan, "output.cluster", "output.other")
	said, err = restWithConfig(t, &hwRun{land: lateLandscape()}, nil, "", refreshPlan, ordinary, restPlan(t))
	if err == nil || !strings.Contains(said, "output.cluster") || strings.Contains(said, "taken-in") {
		t.Errorf("refresh with a missing check instance: %v\n%s", err, said)
	}
}

func TestRestReplansAfterTemporaryRefreshFailure(t *testing.T) {
	t.Setenv(settleVariable, "10")
	endpoint := driftOf("kubernetes_cluster", lateObject(lateCluster, attrs{"api_endpoint": nil}), lateCluster)
	script := "printf '%s\n' 'Error: Could not read quota with data.k0rdent_project_quota.this[0], The platform answered 500' > refresh-error"
	said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, nil, script, "", restPlan(t, endpoint), restPlan(t))
	if err != nil || !strings.Contains(said, "plan 2 is quiet") || strings.Contains(said, "taken-in") || !strings.Contains(said, "The platform answered 500") {
		t.Errorf("temporary refresh failure: %v\n%s", err, said)
	}
}

func TestRestDeadlineCutsSecondRead(t *testing.T) {
	t.Setenv(settleVariable, "1")
	land := lateLandscape()
	land.cluster = func(ctx context.Context, _ string) (lateClusterState, error) {
		limit, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		<-limit.Done()
		return lateClusterState{}, limit.Err()
	}
	drift := driftOf("kubernetes_cluster", lateObject(lateCluster, attrs{"api_endpoint": nil}), lateCluster)
	start := time.Now()
	said, err := restWithConfig(t, &hwRun{land: land}, nil, "", "", restPlan(t, drift))
	if err == nil || !strings.Contains(said, "still not settled") || time.Since(start) >= 3*time.Second {
		t.Errorf("second read exceeded the deadline: %v\n%s", err, said)
	}
}

func TestSettlementWindows(t *testing.T) {
	t.Setenv(envVar("OPERATION_TIMEOUT"), "5h")
	t.Setenv(settleVariable, "")
	t.Setenv("REAL_API_NODE_WAIT", "")
	if wait, err := settleTime(); err != nil || wait != 5*time.Hour {
		t.Errorf("settling window: %v, %v", wait, err)
	}
	if wait, err := nodeWait(); err != nil || wait != 5*time.Hour {
		t.Errorf("node window: %v, %v", wait, err)
	}
	t.Setenv(settleVariable, "11")
	if wait, err := nodeWait(); err != nil || wait != 11*time.Second {
		t.Errorf("node fallback window: %v, %v", wait, err)
	}
	t.Setenv("REAL_API_NODE_WAIT", "13")
	if wait, err := nodeWait(); err != nil || wait != 13*time.Second {
		t.Errorf("node override window: %v, %v", wait, err)
	}
}

func TestLateCountsFollowPlanVariables(t *testing.T) {
	plan, err := readSavedPlan([]byte(`{"variables":{"worker_counts":{"value":{"workers":3}},"pool_check_counts":{"value":{"workers":2}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	cluster := func(n float64) attrs { return attrs{"node_pool": attrs{"workers": attrs{"node_count": n}}} }
	group := func(n float64) attrs { return attrs{"node_pool": attrs{"workers": attrs{"size": n}}} }
	late := lateValues{plan: plan, land: lateLandscape()}
	for _, tc := range []struct {
		name   string
		change plannedResource
		want   verdict
	}{
		{"overlay wins on cluster", driftOf("kubernetes_cluster", cluster(1), cluster(2)), right},
		{"workers variable still sizes group", driftOf("instance_group", group(1), group(3)), right},
		{"layout is independent of state", driftOf("kubernetes_cluster", cluster(2), cluster(3)), pending},
	} {
		if got, said := late.drift(t.Context(), tc.change); got != tc.want {
			t.Errorf("%s: verdict %d, want %d: %s", tc.name, got, tc.want, said)
		}
	}
}
