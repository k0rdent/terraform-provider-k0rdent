package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

func TestReservedHardwareCapacity(t *testing.T) {
	free := reservedMachine("free-a", "org-a", "Ready", "")
	otherFree := reservedMachine("free-b", "org-a", "Ready", "")
	busy := reservedMachine("busy", "org-a", "InUse", `,"instanceId":"instance-a"`)
	held := reservedMachine("held", "org-a", "Ready", `,"instanceId":"instance-a"`)
	stuck := reservedMachine("stuck", "org-a", "Ready", `,"instanceTypeId":"old-type"`)
	foreign := reservedMachine("foreign", "org-b", "Ready", "")
	failed := reservedMachine("error", "org-a", "Error", "")
	for _, tc := range []struct {
		name, source, budget, pools, body, failure string
		wantBudget, wantFree                       int64
		short, setting                             bool
	}{
		{name: "free", body: machineList(free, otherFree, foreign), wantBudget: 2, wantFree: 2},
		{name: "in_use_and_stuck", body: machineList(free, busy, stuck), wantBudget: 3, wantFree: 1, short: true},
		{name: "ready_with_instance_id", body: machineList(free, otherFree, held), wantBudget: 3, wantFree: 2},
		{name: "error_phase", body: machineList(free, otherFree, failed), wantBudget: 3, wantFree: 2},
		{name: "fewer_than_declared", pools: "nico/gpu=3", body: machineList(free, otherFree), wantBudget: 2, wantFree: 2, short: true},
		{name: "over_budget", budget: "2", body: machineList(free, otherFree, busy), failure: "above", setting: true},
		{name: "over_hard_limit", budget: "4", body: machineList(free, otherFree), failure: "REAL_API_NODE_BUDGET", setting: true},
		{name: "unreadable", failure: "read reserved Machines"},
		{name: "empty", body: machineList(), failure: "no Machines"},
		{name: "only_foreign", body: machineList(foreign), failure: "no Machines"},
		{name: "unknown_phase", body: machineList(free, otherFree, reservedMachine("odd", "org-a", "Other", "")), wantBudget: 3, wantFree: 2},
		{name: "no_phase_yet", body: machineList(free, otherFree, reservedMachine("odd", "org-a", "", "")), wantBudget: 3, wantFree: 2},
		{name: "foreign_unknown_phase", body: machineList(free, otherFree, reservedMachine("odd", "org-b", "Other", "")), wantBudget: 2, wantFree: 2},
		{name: "foreign_odd_shape", body: machineList(free, otherFree, reservedMachine("odd", "org-b", "Ready", `,"instanceId":null`), strings.Replace(foreign, `"Ready"`, "7", 1)), wantBudget: 2, wantFree: 2},
		{name: "unassigned", body: machineList(free, otherFree, strings.Replace(foreign, `"k0rdent.io/org_pool":"org-b"`, "", 1)), wantBudget: 2, wantFree: 2},
		{name: "unreadable_owner", body: machineList(free, otherFree, strings.Replace(foreign, `"org-b"`, "7", 1)), failure: "shape"},
		{name: "wrong_allocation_shape", body: machineList(free, reservedMachine("odd", "org-a", "Ready", `,"instanceId":null`)), failure: "shape"},
		{name: "wrong_list_shape", body: `{"items":[]}`, failure: "shape"},
		{name: "partial_list", body: strings.Replace(machineList(free, otherFree), `"resourceVersion":"10"`, `"resourceVersion":"10","continue":"next"`, 1), failure: "shape"},
		{name: "unversioned", body: strings.Replace(machineList(free, otherFree), `"resourceVersion":"10"`, `"resourceVersion":"0"`, 1), failure: "shape"},
		{name: "duplicate", body: machineList(free, free), failure: "shape"},
		{name: "ambiguous_pool", pools: "nico/gpu=2 nico/cpu=1", body: machineList(free, otherFree), failure: "one capacity pool", setting: true},
		{name: "invalid_source", source: "typo", body: machineList(free, otherFree), failure: "REAL_API_CAPACITY_SOURCE", setting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := reservationEnv(t, tc.body)
			if tc.source != "" {
				e["REAL_API_CAPACITY_SOURCE"] = tc.source
			}
			if tc.budget != "" {
				e[hardwareNodeBudget] = tc.budget
			}
			if tc.pools != "" {
				e["REAL_API_CAPACITY_POOLS"] = tc.pools
			}
			d := hardwareReleaseDriver{do: e, report: io.Discard}
			capacity, err := d.capacity(t.Context(), false)
			switch {
			case tc.failure != "":
				if err == nil || !strings.Contains(err.Error(), tc.failure) || strings.Contains(err.Error(), "fixture-stderr") {
					t.Fatalf("capacity = %+v, %v, want %q", capacity, err, tc.failure)
				}
				if beyondRepair(err) != tc.setting {
					t.Fatalf("%v ends the run at once = %t, want %t", err, !tc.setting, tc.setting)
				}
				if capacity.Budget != 0 || len(capacity.Pools) != 0 {
					t.Fatalf("invalid reading provided capacity: %+v", capacity)
				}
				if d.requireQuotaCap(t.Context()) == nil {
					t.Fatal("the startup cap check accepted the invalid reservation")
				}
			default:
				if tc.short != errors.Is(err, errHardwareCapacityInsufficient) || !tc.short && err != nil {
					t.Fatalf("capacity error = %v, want shortage %t", err, tc.short)
				}
				if capacity.Budget != tc.wantBudget || len(capacity.Pools) != 1 || capacity.Pools[0].Free != tc.wantFree {
					t.Fatalf("capacity = %+v, want cap %d, free %d", capacity, tc.wantBudget, tc.wantFree)
				}
			}
		})
	}
}

func TestHardwareCapacityDoesNotFallBackToTheReservation(t *testing.T) {
	e := reservationEnv(t, machineList(reservedMachine("a", "org-a", "Ready", ""), reservedMachine("b", "org-a", "Ready", "")))
	delete(e, "REAL_API_CAPACITY_SOURCE")
	prom := httptest.NewServer(hardwareCapacityHTTP(t, []int{0}, 0, ""))
	defer prom.Close()
	e["REAL_API_PROMETHEUS_URL"] = prom.URL + "/prometheus/api/v1/query"
	e["REAL_API_PROMETHEUS_TOKEN"] = "fixture-prom-secret"
	e["REAL_API_CAPACITY_POOLS"] = "bmaas/gpu=2"
	quota := hardwareQuotaHTTP(t, "3")

	for _, forbidden := range []bool{false, true} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if forbidden && r.Method == http.MethodGet {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			quota.ServeHTTP(w, r)
		}))
		e["K0RDENT_ENDPOINT"] = api.URL
		c, err := checkHardwareCapacity(t.Context(), e)
		api.Close()
		if forbidden {
			if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
				t.Fatalf("forbidden quota gave %+v, %v", c, err)
			}
		} else if !errors.Is(err, errHardwareCapacityInsufficient) || len(c.Pools) != 1 || c.Pools[0].Free != 0 {
			t.Fatalf("zero Prometheus count gave %+v, %v", c, err)
		}
	}
}

// reservedLandscape reads the capacity as a hardware run does, and fakes the rest.
type reservedLandscape struct {
	landscape
	d hardwareReleaseDriver
}

func (r *reservedLandscape) capacity(ctx context.Context, busy bool) (hardwareCapacity, error) {
	return r.d.capacity(ctx, busy)
}

func TestAFailedMachineReadDoesNotEndTheRun(t *testing.T) {
	e := reservationEnv(t, machineList(reservedMachine("a", "org-a", "Ready", ""), reservedMachine("b", "org-a", "Ready", "")))
	kubectl := filepath.Join(filepath.SplitList(e["PATH"])[0], "kubectl")
	body, err := os.ReadFile(kubectl)
	if err != nil {
		t.Fatal(err)
	}
	for name, lost := range map[string]string{
		"two failed reads": `echo >>"$0.reads"; [ "$(wc -l <"$0.reads")" -gt 2 ] || exit 1`,
		"never readable":   "exit 1",
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(kubectl, []byte(strings.Replace(string(body), "\n", "\n"+lost+"\n", 1)), 0o700); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				p := hardwarePool{runner: &reservedLandscape{d: hardwareReleaseDriver{do: e, report: io.Discard}}, report: io.Discard, ledger: &usageLedger{},
					waiting: []pooledCase{{hardwareCase: hardwareCase{name: "case", nodes: 1}}}}
				start := time.Now()
				err := p.measure(t.Context())
				if lost == "exit 1" {
					if !errors.Is(err, errUsageUnknown) || time.Since(start) < hardwareturn.OutageLimit {
						t.Fatalf("after %s: %v, want the run to end after an hour without a reading", time.Since(start), err)
					}
				} else if err != nil || time.Since(start) != 2*capacityRecheck {
					t.Fatalf("after %s: %v, want the case to start after two more readings", time.Since(start), err)
				}
			})
		})
	}
}

func TestReservedHardwareCapacityRereadsBeforeAdmission(t *testing.T) {
	free := reservedMachine("free", "org-a", "Ready", "")
	stuck := reservedMachine("stuck", "org-a", "Ready", `,"instanceTypeId":"old-type"`)
	d := hardwareReleaseDriver{do: reservationEnv(t, machineList(free, stuck)), report: io.Discard,
		measured: &hardwareCapacity{Budget: 2, Pools: []hardwarePoolCapacity{{Required: 2, Free: 2}}}}
	c, err := d.capacity(t.Context(), false)
	if !errors.Is(err, errHardwareCapacityInsufficient) || len(c.Pools) != 1 || c.Pools[0].Free != 1 {
		t.Fatalf("admission got %+v, %v, want one free Machine from a fresh read", c, err)
	}
}

func TestReservedHardwareUsageListsProjectClusters(t *testing.T) {
	e := reservationEnv(t, "")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			fmt.Fprint(w, `{"access_token":"fixture","token_type":"Bearer","expires_in":900}`)
		case strings.HasSuffix(r.URL.Path, "/projects/project-a/compute/clusters"):
			fmt.Fprint(w, `{"totalCount":1,"clusters":[{"id":"cluster-a","uid":"00000000-0000-0000-0000-000000000001","state":"active","nodePools":[{"nodeCount":2}]}]}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer api.Close()
	e["K0RDENT_ENDPOINT"] = api.URL
	d := hardwareReleaseDriver{do: e}
	u, err := d.usage(t.Context())
	if err != nil || u.used == nil || *u.used != 2 || u.shared || len(u.clusters) != 1 {
		t.Fatalf("usage = %+v, error %v, want two nodes from one project cluster", u, err)
	}
}

func TestHardwareResumeRejectsChangingCapacitySource(t *testing.T) {
	e := env{}
	endpoint := &url.URL{Scheme: "https", Host: "api.example.com"}
	r := releaseReceipt{Version: treeReceiptVersion, Environment: proofHardware, Tree: strings.Repeat("a", 40)}
	previous := hardwareProgress{Scope: hardwareScope(e, endpoint), Receipt: r}
	e["REAL_API_CAPACITY_SOURCE"] = "org-machines"
	d := hardwareReleaseDriver{directory: t.TempDir(), progress: hardwareProgress{Scope: hardwareScope(e, endpoint), Receipt: r}}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), previous); err != nil {
		t.Fatal(err)
	}
	if err := d.loadProgress(); err == nil || !strings.Contains(err.Error(), "different scope") {
		t.Fatalf("resume error = %v, want different scope", err)
	}
}

func TestHardwareProofRequiresKnownCapacitySource(t *testing.T) {
	for _, source := range []string{"", "unknown", "quota-prometheus", "org-machines"} {
		step := releaseStep{hardwareTerraform, stepSweep}
		r := releaseReceipt{Environment: proofHardware, Steps: []releaseProofRow{{releaseStep: step, Status: proofPassed}}}
		if err := decodeProofJSON([]byte(fmt.Sprintf(`{"capacity_source":%q}`, source)), &r); err != nil {
			t.Fatal(err)
		}
		err := verifyHardwareReceipt(r, []releaseStep{step}, "", "", false)
		known := source == "quota-prometheus" || source == "org-machines"
		if known && err != nil || !known && (err == nil || !strings.Contains(err.Error(), "capacity source")) {
			t.Errorf("source %q: proof error %v", source, err)
		}
	}
}

func reservationEnv(t *testing.T, body string) env {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$*" = '--context=fixture get --raw=/apis/nico.mirantis.com/v1alpha1/machines' ] || exit 2
`
	if body == "" {
		script += "echo fixture-stderr >&2\nexit 1\n"
	} else {
		script += "cat <<'JSON'\n" + body + "\nJSON\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := hardwarePreflightEnv("", "")
	delete(e, "REAL_API_PROMETHEUS_URL")
	delete(e, "REAL_API_PROMETHEUS_TOKEN")
	e["PATH"] = os.Getenv("PATH")
	e["REAL_API_KUBE_CONTEXT"] = "fixture"
	e["REAL_API_CAPACITY_SOURCE"] = "org-machines"
	e["REAL_API_CAPACITY_POOLS"] = "nico/gpu=2"
	e[hardwareNodeBudget] = "3"
	return e
}

func reservedMachine(name, org, phase, allocation string) string {
	return fmt.Sprintf(`{"kind":"Machine","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"name":%q},"spec":{"labels":{"k0rdent.io/org_pool":%q},"phase":%q%s}}`, name, org, phase, allocation)
}

func machineList(items ...string) string {
	return `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[` + strings.Join(items, ",") + "]}"
}
