package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestPipelineRechecksNodeCountAndMachineTypeBeforeStarting(t *testing.T) {
	for _, tc := range []struct {
		name, machine       string
		defaultControlPlane int
	}{
		{"more nodes", "gpu", 2},
		{"changed machine", "other-gpu", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			pools, err := d.clusterPools(t.Context(), platformClusterType)
			if err != nil {
				t.Fatal(err)
			}
			changed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/v1/regions/region-a/compute/cluster-types/"+platformClusterType {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				fmt.Fprintf(w, `{"status":"available","nodePools":[{"id":"control-plane","role":"control-plane","nodeCountDefault":%d,"machineType":%q},{"id":"workers","role":"worker","nodeCountDefault":0,"machineType":"gpu"}]}`,
					tc.defaultControlPlane, tc.machine)
			}))
			defer changed.Close()
			d.api, err = k0rdent.New(changed.URL)
			if err != nil {
				t.Fatal(err)
			}
			step := releaseStep{hardwareTerraform, stepPipelineCore}
			c, err := d.pipelineCase(step, pipelineTestPrefix+"AdoptBeforeDestroy", pools)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.run(t.Context()); !errors.Is(err, errHardwareCapacityInsufficient) {
				t.Errorf("stale capacity was not refused: %v", err)
			}
			if _, err := os.Stat(d.do["CALLS"]); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the case started with stale capacity: %v", err)
			}
		})
	}
}
