package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFreeServersReadsThePoolOfTheClusterType(t *testing.T) {
	free := map[string]int{"gpu": 1, "big": 2, "cpu": 9}
	for name, tc := range map[string]struct {
		pools    string
		machines []string
		want     int64
		fails    string
	}{
		"one pool":                    {pools: "nico/gpu=3", machines: []string{"gpu", "gpu"}, want: 1},
		"the other pool isn't added":  {pools: "nico/cpu=3 nico/gpu=3", machines: []string{"gpu"}, want: 1},
		"two machine types":           {pools: "nico/cpu=3 nico/gpu=3 nico/big=1", machines: []string{"cpu", "big"}, want: 2},
		"no pool for the type":        {pools: "nico/cpu=3", machines: []string{"gpu"}, fails: "names 0 pools"},
		"two providers for the type":  {pools: "nico/gpu=3 metal/gpu=3", machines: []string{"gpu"}, fails: "names 2 pools"},
		"a cluster type without pool": {pools: "nico/gpu=3", fails: "no node pool"},
	} {
		t.Run(name, func(t *testing.T) {
			types := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/auth/token"):
					_, _ = fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
				case strings.HasSuffix(r.URL.Path, "/compute/cluster-types/chosen"):
					types++
					var pools []string
					for i, machine := range tc.machines {
						pools = append(pools, fmt.Sprintf(`{"id":"p%d","role":"worker","machineType":"/v1/regions/local/infrastructure/machine-types/%s"}`, i, machine))
					}
					_, _ = fmt.Fprintf(w, `{"id":"chosen","version":1,"status":"available","nodePools":[%s]}`, strings.Join(pools, ","))
				default:
					answerFree(w, r, free)
				}
			}))
			defer server.Close()
			for key, value := range map[string]string{
				capacityURL: server.URL + "/api/v1/query", capacityPools: tc.pools, "REAL_API_PROMETHEUS_TOKEN": "",
				"K0RDENT_ENDPOINT": server.URL, "K0RDENT_REGION": "local", "REAL_API_CLUSTER_TYPE": "chosen",
				"K0RDENT_CLIENT_ID": "id", "K0RDENT_CLIENT_SECRET": "fixture-client-secret",
			} {
				t.Setenv(key, value)
			}
			read := freeServers()
			for range 2 {
				got, err := read(t.Context())
				if tc.fails == "" && (err != nil || got != tc.want) || tc.fails != "" && (err == nil || !strings.Contains(err.Error(), tc.fails)) {
					t.Fatalf("read %d, %v, want %d or %q", got, err, tc.want, tc.fails)
				}
			}
			if tc.fails == "" && types != 1 {
				t.Errorf("read the cluster type %d times, want once", types)
			}
		})
	}
}

// answerFree is a Prometheus that knows the free count of each machine type.
func answerFree(w http.ResponseWriter, r *http.Request, free map[string]int) {
	query, now := r.URL.Query().Get("query"), r.URL.Query().Get("time")
	for machine, count := range free {
		if !strings.Contains(query, fmt.Sprintf("machine_type=%q", machine)) {
			continue
		}
		value := fmt.Sprint(count)
		if strings.HasPrefix(query, "timestamp(") {
			value = now
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"kind":"free","provider":"nico","region":"local","machine_type":%q},"value":[%s,%q]}]}}`, machine, now, value)
		return
	}
	http.Error(w, "unknown query", http.StatusBadRequest)
}

func TestFreeServersNeedsBothSettings(t *testing.T) {
	for _, set := range []string{"", capacityURL, capacityPools} {
		t.Setenv(capacityURL, "")
		t.Setenv(capacityPools, "")
		if set != "" {
			t.Setenv(set, "value")
		}
		if freeServers() != nil {
			t.Errorf("with only %q set there's a reader", set)
		}
	}
}
