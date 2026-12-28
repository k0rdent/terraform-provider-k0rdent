package main

import (
	"io"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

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
