package realapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

var restBuild = map[string]bool{"cluster": true, "instance_group": true, "vpc_peering": true, "security_group": true}

func fullRestSnapshot(t *testing.T) (attrs, map[string]attrs, map[string]attrs) {
	t.Helper()
	var plan attrs
	if err := json.Unmarshal([]byte(restPlanFor(t, restBuild)), &plan); err != nil {
		t.Fatal(err)
	}
	cluster := lateObject(lateCluster, attrs{"state": "active"})
	group := lateObject(lateGroup, attrs{"state": "active"})
	clusterSide := attrs{"id": "p-c", "vpc": "vpc-c", "remote_vpc": "/networking/vpcs/vpc-g", "state": "active"}
	groupSide := attrs{"id": "p-g", "vpc": "vpc-g", "remote_vpc": "vpc-c", "state": "active"}
	host := func(id string, addresses ...any) attrs {
		return attrs{"id": id, "network_interfaces": []any{attrs{"ip_addresses": addresses}}}
	}
	resources := map[string]attrs{
		resourceName(clusterAddress):                         cluster,
		resourceName(groupAddress):                           group,
		"data." + resourceName(clusterAddress):               lateObject(cluster, nil),
		"data." + resourceName("instances.hosts[0]"):         {"instances": []any{host("h1", "10.1.0.1", "10.0.0.1"), host("h2", "10.0.0.2")}},
		resourceName(`vpc_peering.this["cluster-to-hosts"]`): clusterSide,
		resourceName(`vpc_peering.this["hosts-to-cluster"]`): groupSide,
		"data." + resourceName("vpc_peerings.cluster[0]"):    {"peerings": []any{attrs{"id": "p-c", "remote_vpc": "vpc-g", "state": "active"}}},
	}
	var rows []any
	for address, values := range resources {
		rows = append(rows, attrs{"address": address, "values": values})
	}
	plan["prior_state"] = attrs{"values": attrs{"root_module": attrs{"resources": rows}}}
	plan["variables"] = attrs{"ssh_users": attrs{"value": attrs{"z": attrs{}, "ops": attrs{}}}}
	outputs := map[string]attrs{
		"ssh":            {"hosts": []any{"ssh -i <your private key> ops@10.0.0.1  # h1", "ssh -i <your private key> ops@10.1.0.1  # h1", "ssh -i <your private key> ops@10.0.0.2  # h2"}},
		"kubernetes_api": {"endpoint": lateServer, "test_the_group": []any{"nc -vz -w 5 10.0.0.1 22  # h1", "nc -vz -w 5 10.1.0.1 22  # h1", "nc -vz -w 5 10.0.0.2 22  # h2"}},
		"cluster":        {"id": "c", "nodes": 2.0, "vpc": "vpc-c on nico", "state": "active"},
		"instance_group": {"id": "g", "state": "active", "vpc": "vpc-g", "hosts": []any{"h1: running, healthy", "h2: running, healthy"}},
		"vpc_peering":    {"p-c": "cluster-to-hosts, active", "p-g": "hosts-to-cluster, active"},
		"scorecard": {"quota": "within every limit", "control plane": "not reported", "cluster": "made c, active, with ops, z on every node",
			"instance group": "made g, active, 2 of 2 hosts ready", "file store": "off. build.file_store, needs a share type in the region", "vpc peering": "both sides declared, active and active, the cluster's side active"},
	}
	changes := attrs{}
	for name, value := range outputs {
		changes[name] = attrs{"actions": []string{"no-op"}, "before": value, "after": value}
	}
	plan["output_changes"] = changes
	return plan, resources, outputs
}

func restJSON(t *testing.T, plan attrs) string {
	t.Helper()
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRestChecksQuietSnapshot(t *testing.T) {
	t.Setenv(settleVariable, "1")
	for _, tc := range []struct {
		name, want string
		change     func(map[string]attrs, map[string]attrs, *lateReads)
	}{
		{"healthy", "final state was checked", nil},
		{"empty host list", "instances.hosts[0]", func(r, _ map[string]attrs, _ *lateReads) {
			r["data."+resourceName("instances.hosts[0]")]["instances"] = []any{}
		}},
		{"wrong ssh user", "output ssh", func(_, o map[string]attrs, _ *lateReads) {
			array(o["ssh"]["hosts"])[0] = "ssh -i <your private key> z@10.0.0.1  # h1"
		}},
		{"wrong ssh address", "10.9.9.9", func(_, o map[string]attrs, _ *lateReads) {
			array(o["ssh"]["hosts"])[0] = "ssh -i <your private key> ops@10.9.9.9  # h1"
		}},
		{"wrong total", "node_count", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["node_count"] = 3.0
		}},
		{"configured pool absent", "node_pool.workers.node_count", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["node_pool"] = attrs{}
		}},
		{"wrong pool count", "node_pool.workers.node_count", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["node_pool"] = attrs{"workers": attrs{"node_count": 2.0}}
		}},
		{"unhealthy host", "unhealthy", func(_, _ map[string]attrs, l *lateReads) {
			read := l.hosts
			l.hosts = func(ctx context.Context, id string) ([]lateHost, error) {
				hosts, err := read(ctx, id)
				hosts[0].Health.State = "unhealthy"
				return hosts, err
			}
		}},
		{"one of the cluster's hosts missing", "hosts per node_pool", func(_, _ map[string]attrs, l *lateReads) {
			read := l.clusterHosts
			l.clusterHosts = func(ctx context.Context, id string) ([]lateHost, error) {
				hosts, err := read(ctx, id)
				return hosts[:1], err
			}
		}},
		{"pool short on the platform", "node_pools on platform", func(_, _ map[string]attrs, l *lateReads) {
			read := l.cluster
			l.cluster = func(ctx context.Context, id string) (lateClusterState, error) {
				cluster, err := read(ctx, id)
				cluster.NodePools[1].NodeCount = 0
				return cluster, err
			}
		}},
		{"wrong endpoint", "api_endpoint", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["api_endpoint"] = "https://other.example"
		}},
		{"wrong CA", "cluster_ca_certificate", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["cluster_ca_certificate"] = "must not appear in results"
		}},
		{"second lowest VPC", "vpc-c-next", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(clusterAddress)]["vpc"] = "vpc-c-next"
		}},
		{"one peering side points elsewhere", "another-vpc", func(r, _ map[string]attrs, _ *lateReads) {
			r[resourceName(`vpc_peering.this["hosts-to-cluster"]`)]["remote_vpc"] = "another-vpc"
		}},
		{"hosted control plane not ready", "control plane", func(_, _ map[string]attrs, l *lateReads) {
			read := l.cluster
			l.cluster = func(ctx context.Context, id string) (lateClusterState, error) {
				cluster, err := read(ctx, id)
				cluster.ControlPlane.Hosted = &struct{ State string }{"degraded"}
				return cluster, err
			}
		}},
		{"credentials with another CA", "cluster_ca_certificate", func(_, _ map[string]attrs, l *lateReads) {
			l.access = func(context.Context, string) (string, string, error) {
				return lateServer, "must not appear in results", nil
			}
		}},
		{"list entry missing", "vpc_peerings.cluster[0]", func(r, _ map[string]attrs, _ *lateReads) {
			r["data."+resourceName("vpc_peerings.cluster[0]")]["peerings"] = []any{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, resources, outputs := fullRestSnapshot(t)
			land := lateLandscape()
			if tc.change != nil {
				tc.change(resources, outputs, land)
			}
			said, err := restWithConfig(t, &hwRun{land: land}, restBuild, "", "", restJSON(t, plan))
			if (err == nil) != (tc.change == nil) || !strings.Contains(said, tc.want) || strings.Contains(said, "must not appear in results") {
				t.Errorf("quiet snapshot: %v\n%s", err, said)
			}
		})
	}
}

func TestRestNotesAClusterWithoutListedHosts(t *testing.T) {
	t.Setenv(settleVariable, "2")
	plan, _, _ := fullRestSnapshot(t)
	land := lateLandscape()
	land.clusterHosts = func(context.Context, string) ([]lateHost, error) { return nil, nil }
	said, err := restWithConfig(t, &hwRun{land: land}, restBuild, "", "", restJSON(t, plan))
	if err != nil || !strings.Contains(said, "the platform lists no hosts for the cluster") {
		t.Errorf("got %v\n%s", err, said)
	}
}

func TestRestOnlyIgnoresHostAddressOrder(t *testing.T) {
	t.Setenv(settleVariable, "2")
	for _, tc := range []struct {
		name, key string
		value     []any
		wantPass  bool
	}{
		{"ssh", "hosts", []any{"ssh -i <your private key> ops@10.0.0.2  # h2", "ssh -i <your private key> ops@10.1.0.1  # h1", "ssh -i <your private key> ops@10.0.0.1  # h1"}, true},
		{"kubernetes_api", "test_the_group", []any{"nc -vz -w 5 10.0.0.2 22  # h2", "nc -vz -w 5 10.1.0.1 22  # h1", "nc -vz -w 5 10.0.0.1 22  # h1"}, true},
		{"filtering", "rules", []any{"deny all", "permit ssh"}, false},
		{"filtering", "attached", []any{"default group", "walkthrough group"}, false},
	} {
		t.Run(tc.name+"/"+tc.key, func(t *testing.T) {
			plan, _, outputs := fullRestSnapshot(t)
			before := outputs[tc.name]
			if before == nil {
				before = attrs{tc.key: []any{tc.value[1], tc.value[0]}}
			}
			object(plan["output_changes"])[tc.name] = attrs{"actions": []string{"update"},
				"before": before, "after": lateObject(before, attrs{tc.key: tc.value})}
			said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, restBuild, "exit 2", "", restJSON(t, plan))
			if (err == nil) != tc.wantPass || !strings.Contains(said, "output "+tc.name) {
				t.Errorf("address order verdict: %v\n%s", err, said)
			}
			if tc.wantPass && strings.Count(said, "the platform returned the hosts' addresses in another order in output "+tc.name) < 2 {
				t.Errorf("address order missing from the pass and note: %s", said)
			}
		})
	}
}

func TestRestWaitsForDataSourcesToAgree(t *testing.T) {
	t.Setenv(settleVariable, "15")
	for _, tc := range []struct {
		name, want string
		stale      func(map[string]attrs)
	}{
		{"cluster data one read ahead", "data.k0rdent_kubernetes_cluster.this[0].state", func(r map[string]attrs) {
			r[resourceName(clusterAddress)]["state"] = "creating"
		}},
		{"peering list late", "data.k0rdent_vpc_peerings.cluster[0].peerings.id", func(r map[string]attrs) {
			r["data."+resourceName("vpc_peerings.cluster[0]")]["peerings"] = []any{}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first, resources, _ := fullRestSnapshot(t)
			tc.stale(resources)
			second, _, _ := fullRestSnapshot(t)
			said, err := restWithConfig(t, &hwRun{land: lateLandscape()}, restBuild, "", "", restJSON(t, first), restJSON(t, second))
			if err != nil || !strings.Contains(said, "plan 2 is quiet") || !strings.Contains(said, tc.want) {
				t.Errorf("data source did not settle: %v\n%s", err, said)
			}
		})
	}
}

func TestRestClusterCredentialsUsePlatformEndpoint(t *testing.T) {
	t.Setenv(settleVariable, "2")
	for _, tc := range []struct {
		name, server, ca, note string
		noEndpoint             bool
	}{
		{"hosted access", "https://credentials.example", "different-ca", "the credentials server https://credentials.example differs", false},
		{"no endpoint", "https://credentials.example", "different-ca", "the platform reports no cluster endpoint", true},
		{"whitespace in the bundle", lateServer, " \n" + lateCA + "\n", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, resources, outputs := fullRestSnapshot(t)
			land := lateLandscape()
			land.access = func(context.Context, string) (string, string, error) { return tc.server, tc.ca, nil }
			if tc.noEndpoint {
				read := land.cluster
				land.cluster = func(ctx context.Context, id string) (lateClusterState, error) {
					cluster, err := read(ctx, id)
					cluster.ControlPlane.Endpoint = nil
					return cluster, err
				}
				for _, address := range []string{resourceName(clusterAddress), "data." + resourceName(clusterAddress)} {
					resources[address]["api_endpoint"], resources[address]["cluster_ca_certificate"] = nil, nil
				}
				outputs["kubernetes_api"]["endpoint"] = "not reported yet"
			}
			said, err := restWithConfig(t, &hwRun{land: land}, restBuild, "", "", restJSON(t, plan))
			if err != nil || !strings.Contains(said, tc.note) || strings.Contains(said, "different-ca") {
				t.Errorf("credentials validation: %v\n%s", err, said)
			}
		})
	}
}
