package poolcapacity

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestParsePools(t *testing.T) {
	got, err := ParsePools("us-west", " bare/h100=4\nbare/h200=1 ")
	want := []Pool{
		{Provider: "bare", Region: "us-west", MachineType: "h100", Required: 4},
		{Provider: "bare", Region: "us-west", MachineType: "h200", Required: 1},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ParsePools = %+v, %v, want %+v", got, err, want)
	}
	for name, tc := range map[string]struct{ region, spec, says string }{
		"no region":  {"", "bare/h100=4", "K0RDENT_REGION"},
		"no pool":    {"us-west", " ", "at least one"},
		"no count":   {"us-west", "bare/h100", "node_count"},
		"zero count": {"us-west", "bare/h100=0", "node_count"},
		"no type":    {"us-west", "bare=4", "node_count"},
		"twice":      {"us-west", "bare/h100=4 bare/h100=1", "duplicate"},
	} {
		if _, err := ParsePools(tc.region, tc.spec); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want an error that says %q", name, err, tc.says)
		}
	}
}

func TestNewRefusesAnUnsafeEndpoint(t *testing.T) {
	for _, endpoint := range []string{"", "http://metrics.example/api/v1/query", "https://metrics.example/", "https://user@metrics.example/api/v1/query"} {
		if _, err := New(endpoint, ""); err == nil {
			t.Errorf("New(%q) succeeded", endpoint)
		}
	}
	if _, err := New("https://metrics.example/api/v1/query", "a\nb"); err == nil {
		t.Error("New took a token with a line break")
	}
}

func TestFree(t *testing.T) {
	const now = 1_000_000
	pool := Pool{Provider: "bare", Region: "us-west", MachineType: "h100", Required: 1}
	for name, tc := range map[string]struct {
		count, machineType string
		age, status        int
		says               string
	}{
		"free":         {count: "3"},
		"stale":        {count: "3", age: 120, says: "stale"},
		"from later":   {count: "3", age: -1, says: "stale or future"},
		"half a node":  {count: "2.5", says: "nonnegative node count"},
		"other pool":   {count: "3", machineType: "h200", says: "outside the requested"},
		"server error": {count: "3", status: http.StatusBadGateway, says: "HTTP 502"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.Header.Get("Authorization"); got != "Bearer read-only" {
					t.Errorf("Authorization = %q", got)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				value := tc.count
				if strings.HasPrefix(r.URL.Query().Get("query"), "timestamp(") {
					value = fmt.Sprint(now - tc.age)
				}
				machine := pool.MachineType
				if tc.machineType != "" {
					machine = tc.machineType
				}
				fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"kind":"free","provider":"bare","region":"us-west","machine_type":%q},"value":[%d,%q]}]}}`,
					machine, now, value)
			}))
			defer server.Close()
			reader, err := New(server.URL+"/api/v1/query", "read-only")
			if err != nil {
				t.Fatal(err)
			}
			free, err := reader.Free(t.Context(), pool, now)
			if tc.says == "" {
				if err != nil || free != 3 {
					t.Errorf("Free = %d, %v, want 3", free, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("Free = %d, %v, want an error that says %q", free, err, tc.says)
			}
		})
	}
}
