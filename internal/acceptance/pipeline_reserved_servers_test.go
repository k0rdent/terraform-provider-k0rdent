package acceptance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

//nolint:paralleltest // The test sets the environment read by the early-delete check.
func TestReservedEarlyDeleteRequiresTheFreeCountBack(t *testing.T) {
	dir := t.TempDir()
	reply := filepath.Join(dir, "machines.json")
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\ncat \"$MACHINE_REPLY\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"), "MACHINE_REPLY": reply,
		"REAL_API_CAPACITY_SOURCE": "org-machines", "REAL_API_KUBE_CONTEXT": "fixture",
		"K0RDENT_REGION": "region-a", "REAL_API_ORGANIZATION_ID": "org-a", "REAL_API_NODE_BUDGET": "3",
		"REAL_API_CAPACITY_POOLS": "nico/gpu=2", "REAL_API_PROMETHEUS_URL": "",
	} {
		t.Setenv(key, value)
	}
	const first = `{"kind":"Machine","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"name":"first"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Ready"}}`
	const second = `{"kind":"Machine","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"name":"second"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Ready"}}`
	const third = `{"kind":"Machine","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"name":"third"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Ready"}}`
	stuck := strings.Replace(first, `"phase":"Ready"`, `"phase":"Ready","instanceTypeId":"old-type"`, 1)
	write := func(items ...string) {
		t.Helper()
		data := `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[` + strings.Join(items, ",") + "]}"
		if err := os.WriteFile(reply, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := poolServers()
	s.free, s.settle, s.limit, s.pause = readPoolServers, 0, 0, time.Second
	// The first server of earlier work isn't back yet. Counted as it is, the
	// baseline would later let it stand in for a server this check loses.
	write(stuck, second)
	if before, err := s.baseline(t.Context()); err == nil {
		t.Fatalf("the check would start with %v while a server is still being returned", before)
	}
	write(first, second)
	before, err := s.baseline(t.Context())
	if err != nil || len(before) != 1 || before[0].Free != 2 {
		t.Fatalf("before = %v, %v, want two free servers", before, err)
	}
	for _, tc := range []struct {
		name     string
		machines []string
		want     string
	}{
		{"one missing", []string{stuck, second}, "Free after the delete: 1 of gpu"},
		{"one missing, and one more reserved", []string{stuck, second, third}, "Free after the delete: 2 of gpu"},
		{"one gone from the reservation", []string{second}, "Free after the delete: 1 of gpu"},
		{"all back", []string{first, second}, ""},
		{"all back, and one more reserved", []string{first, second, third}, ""},
	} {
		write(tc.machines...)
		if err := s.await(t.Context(), before, "cluster-a"); tc.want == "" && err != nil ||
			tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
}

// A server of earlier work can come back while the check runs. The check waits for
// it before its own create, so it can neither fail the check nor hide a loss.
func TestAnEarlyDeleteWaitsForEarlierServers(t *testing.T) {
	t.Parallel()
	for _, back := range []time.Duration{0, 25 * time.Minute, 90 * time.Minute, 24 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			s := poolServers()
			s.whole = true
			s.free = func(context.Context) ([]poolcapacity.Pool, error) {
				free := int64(2)
				if time.Since(start) >= back {
					free = 3
				}
				return []poolcapacity.Pool{{MachineType: "gpu", Free: free, Required: 3}}, nil
			}
			before, err := s.baseline(t.Context())
			if comes := back <= s.limit; comes != (err == nil) || comes && before[0].Free != 3 {
				t.Errorf("a server back after %s: started with %v, %v", back, before, err)
			}
			if took := time.Since(start); took > s.limit {
				t.Errorf("waited %s, above the limit of %s", took, s.limit)
			}
		})
	}
}

// A server comes back to the reservation some time after its cluster is gone,
// and one lost reading says nothing about the servers.
func TestACreateWaitsForAReservedServer(t *testing.T) {
	const ready = `{"metadata":{"name":"a"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Ready"}}`
	const wiping = `{"metadata":{"name":"a"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Cleaning"}}`
	was := quotaRoomWaits
	t.Cleanup(func() { quotaRoomWaits = was })
	setCleanupLandscape(t, true, "https://hardware.example", "fixture")
	dir := t.TempDir()
	for key, value := range map[string]string{
		"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"), "FIXTURE": dir,
		"REAL_API_CAPACITY_SOURCE": "org-machines", "K0RDENT_REGION": "region-a", "REAL_API_ORGANIZATION_ID": "org-a",
		"REAL_API_CAPACITY_POOLS": "nico/gpu=2",
	} {
		t.Setenv(key, value)
	}
	list := func(machine string) string {
		return `echo '{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[` + machine + `]}'`
	}
	for _, tc := range []struct{ name, first, later, budget, want string }{
		{"a failed reading", "exit 1", list(ready), "3", ""},
		{"a server still being wiped", list(wiping), list(ready), "3", ""},
		{"never a free server", list(wiping), list(wiping), "3", "still has no room"},
		{"never readable", "exit 1", "exit 1", "3", "read reserved Machines"},
		{"a wrong setting", list(ready), list(ready), "9", "REAL_API_NODE_BUDGET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quotaRoomWaits = quotaWaits{time.Second, time.Second, 10 * time.Millisecond}
			t.Setenv("REAL_API_NODE_BUDGET", tc.budget)
			script := "#!/bin/sh\necho >>\"$FIXTURE/reads\"\nif [ \"$(wc -l <\"$FIXTURE/reads\")\" -lt 3 ]; then " + tc.first + "; else " + tc.later + "; fi\n"
			if err := errors.Join(os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700), os.WriteFile(filepath.Join(dir, "reads"), nil, 0o600)); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				awaitQuotaRoom(t)
				return
			}
			start := time.Now()
			if err := reservationRoom(t.Context(), 1, quotaRoomWaits, t.Logf); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
			if wrong, waited := tc.budget == "9", time.Since(start) >= time.Second; wrong == waited {
				t.Errorf("gave up after %s", time.Since(start))
			}
		})
	}
}
