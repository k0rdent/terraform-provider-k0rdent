package main

import (
	"io"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func TestStageAllowsOnlyTheObservedOrganizationAndCatalogOmissions(t *testing.T) {
	const catalog = "GET /v1/regions/{region}/compute/cluster-types/{id}"
	accepted, err := readAccepted("../../../ci/fake-drift-accepted.json", "hardware")
	if err != nil {
		t.Fatal(err)
	}
	for operation, paths := range map[string][]string{
		"GET /v1/regions/global/organizations 200": {
			"$.organizations[].memberCount", "$.organizations[].pendingInviteCount",
		},
		catalog + " 200": {
			"$.nodePools[].labels", "$.nodePools[].labels.accelerator", "$.nodePools[].labels.node.kubernetes.io/gpu",
			"$.nodePools[].taints", "$.nodePools[].taints[]", "$.nodePools[].taints[].effect", "$.nodePools[].taints[].key", "$.nodePools[].taints[].value",
		},
		catalog + "/versions/{versionId} 200": {
			"$.nodePools[].labels.node.kubernetes.io/gpu", "$.nodePools[].taints[].value",
		},
	} {
		for _, path := range paths {
			field := "response " + path
			t.Run(operation+" "+field, func(t *testing.T) {
				for _, tc := range []struct {
					field, side, landscape string
					excused                bool
				}{
					{field, "fake", "hardware", true},
					{field, "real", "hardware", false},
					{field, "type", "hardware", false},
					{field, "fake", "kind", false},
					{field + ".unexpected", "fake", "hardware", false},
				} {
					d := difference{field: tc.field, side: tc.side}
					if got := excusedBy(accepted, operation, d, tc.landscape); got != tc.excused {
						t.Errorf("%s (%s, %s): excused = %t, want %t", tc.field, tc.side, tc.landscape, got, tc.excused)
					}
				}
			})
		}
	}
}

func TestHardwareInstanceListAllowsARealOnlyStateMessage(t *testing.T) {
	const hosts = "/v1/regions/local/projects/p/compute/instances"
	const empty = `{"instances":[]}`
	const running = `{"instances":[{"state":"running","uid":"ours"}]}`
	const degraded = `{"instances":[{"state":"degraded","uid":"other","stateMessage":"The host needs attention"}]}`
	recording := func(path string, bodies []string) []exchange {
		var exchanges []exchange
		for _, body := range bodies {
			exchanges = append(exchanges, get(path, shapeOf([]byte(body))...))
		}
		return exchanges
	}

	for _, tc := range []struct {
		name, path, landscape string
		fake, real            []string
		clean                 bool
	}{
		{"stage project inventory plus scoped read", hosts, "hardware", []string{empty, running}, []string{degraded, running}, true},
		{"no fake instance rows", hosts, "hardware", []string{empty}, []string{degraded, running}, false},
		{"fake sends an unexpected message", hosts, "hardware", []string{degraded}, []string{running}, false},
		{"different message types", hosts, "hardware", []string{degraded}, []string{`{"instances":[{"state":"degraded","uid":"other","stateMessage":42}]}`}, false},
		{"unexpected neighboring field", hosts, "hardware", []string{running}, []string{`{"instances":[{"state":"degraded","uid":"other","stateMessage":"The host needs attention","stateReason":"unexpected"}]}`}, false},
		{"kind inventory", hosts, "kind", []string{running}, []string{degraded}, false},
		{"different operation", hosts + "/other", "hardware", []string{running}, []string{degraded}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted, err := readAccepted("../../../ci/fake-drift-accepted.json", tc.landscape)
			if err != nil {
				t.Fatal(err)
			}
			fake, actual := recording(tc.path, tc.fake), recording(tc.path, tc.real)
			clean, report, err := compareFiles(t, fake, actual, accepted,
				"-spec", "../../../internal/k0rdent/spec/openapi.yaml", "-landscape", tc.landscape, "-partial")
			if err != nil || clean != tc.clean {
				t.Errorf("clean = %t, %v, want %t\n%s", clean, err, tc.clean, report)
			}
		})
	}
}

// TestTheCommittedListStillFailsADifferenceBesideIt checks that accepting
// differences in operator-added catalog entries doesn't hide differences in
// surrounding fields or other values the provider reads.
func TestTheCommittedListStillFailsADifferenceBesideIt(t *testing.T) {
	const (
		project = "/v1/regions/{region}/projects/{project}/"
		cluster = "GET " + project + "compute/clusters/{id} 200"
		version = "GET /v1/regions/{region}/compute/cluster-types/{id}/versions/{versionId} 200"
		group   = "GET " + project + "compute/instance-groups/{id} 200"
		hosts   = "GET " + project + "compute/instances 200"
		store   = "GET " + project + "storage/file-stores/{id} 200"
	)
	strings, numbers := map[string]bool{"string": true}, map[string]bool{"number": true}
	for _, tc := range []struct {
		name, operation, field string
		fake, actual           map[string]bool
		excused                bool
	}{
		{"catalog content", version, "$.k8s.services[].name", nil, strings, true},
		{"an unknown key of a service", version, "$.k8s.services[].version", nil, strings, false},
		{"an unknown worker default", version, "$.k8s.workers.defaults.postStartCommands", nil, strings, false},
		{"no service list", version, "$.k8s.services", strings, nil, false},
		{"another type for the service list", version, "$.k8s.services", strings, numbers, false},
		{"no Kubernetes version", version, "$.k8s.k0sVersion", strings, nil, false},
		{"another type for the pool minimum", version, "$.nodePools[].nodeCountMin", numbers, strings, false},
		{"no cluster endpoint", cluster, "$.controlPlane.endpoint.url", strings, nil, false},
		{"no state message", cluster, "$.stateMessage", strings, nil, false},
		{"no pool labels on a cluster", cluster, "$.nodePools[].labels", strings, nil, false},
		{"no reservation", cluster, "$.nodePools[].reservationId", strings, nil, false},
		{"no reservation of a group", group, "$.nodePools[].reservationId", strings, nil, false},
		{"no ready count", group, "$.nodePools[].readyCount", numbers, nil, false},
		{"no MAC address", hosts, "$.instances[].networkConfiguration[].macAddress", strings, nil, false},
		{"no preferred mark", store, "$.exportLocations[].preferred", strings, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accepted, err := readAccepted("../../../ci/fake-drift-accepted.json", "hardware")
			if err != nil {
				t.Fatal(err)
			}
			side := func(types map[string]bool) map[string]fields {
				answer := fields{"response $": strings}
				if types != nil {
					answer["response "+tc.field] = types
				}
				return map[string]fields{tc.operation: answer}
			}
			clean, err := compareRecordings(cliout.New(io.Discard), side(tc.fake), side(tc.actual), accepted, "hardware", true)
			if err != nil || clean != tc.excused {
				t.Errorf("clean = %t, %v, want %t", clean, err, tc.excused)
			}
		})
	}
}

// TestTheCommittedListExcusesProgressOnKindAndNothingBesideIt holds the kind
// lines to the fields that the API sends only while an operation runs.
func TestTheCommittedListExcusesProgressOnKindAndNothingBesideIt(t *testing.T) {
	const cluster = "GET /v1/regions/{region}/projects/{project}/compute/clusters/{id} 200"
	accepted, err := readAccepted("../../../ci/fake-drift-accepted.json", "kind")
	if err != nil {
		t.Fatal(err)
	}
	for field, excused := range map[string]bool{
		"$.nodePools[].progress":                      true,
		"$.nodePools[].progress.nodesReady":           true,
		"$.nodePools[].progress.servers.provisioning": true,
		"$.progressUpdatedAt":                         true,
		"$.operation.progress.current":                true,
		"$.nodePools[].progressNote":                  false,
		"$.nodePools[].drained":                       false,
		"$.operation.progress.currentAttempt":         false,
		"$.progress":                                  false,
	} {
		difference := map[string]fields{cluster: {"response " + field: {"string": true}}}
		clean, err := compareRecordings(cliout.New(io.Discard), map[string]fields{cluster: {}}, difference, accepted, "kind", true)
		if err != nil || clean != excused {
			t.Errorf("%s from the API alone: clean = %t, %v, want %t", field, clean, err, excused)
		}
	}
}
