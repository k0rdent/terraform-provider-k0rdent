package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestTheReceiptSaysWhichGrowthRestShowed(t *testing.T) {
	const line = "grew from 1 to 2 with"
	step, sweep := fixtureStep(stepRest), fixtureStep(stepSweep)
	for _, tc := range []struct {
		name, said, shown string
		most              int
		fails             string
	}{
		// The names go into a path that Make has to accept.
		{"beside a running worker", line, growthBeside, 2, ""},
		{"from zero", "grew from 0 to 1 with", growthFromZero, 1, ""},
		{"from zero with room for two", "grew from 0 to 1 with", "", 2, "has room for a second worker"},
		{"another size", "grew from 2 to 3 with", "", 4, "from which size"},
		{"no size", "grew with", "", 1, "from which size"},
		{"no growth", "", "", 1, "lacks hardware pool results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriverWithCatalogs(t, oneWorkerCatalog(t, 0, tc.most), 0, platformEmptyShareTypePage)
			d.do["REAL_API_CLUSTER_TYPE"] = "one-worker"
			log := strings.Replace(restPassLog, line, tc.said, 1)
			if tc.said == "" {
				log = regexp.MustCompile(`(?m)^PASS real/full-everything-pool-grow-worker.*\n`).ReplaceAllString(restPassLog, "")
			}
			evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+log+"END\n")
			row, err := runHardwareStep(t.Context(), d, step)
			if (err == nil) != (tc.fails == "") || err != nil && !strings.Contains(err.Error(), tc.fails) || row.GrowthShown != tc.shown {
				t.Fatalf("row %+v, %v, want growth %q and error %q", row, err, tc.shown, tc.fails)
			}
			if entry := d.journalEntry(row, nil); entry.GrowthShown != tc.shown {
				t.Errorf("the journal says %q, want %q", entry.GrowthShown, tc.shown)
			}
			receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
			if err := verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true); (err == nil) != (tc.shown != "") {
				t.Errorf("verification returned %v", err)
			}
			notes := receipt.releaseNotes()
			for _, want := range []string{"Worker growth on hardware: 0 to 1", "1 to 2, wasn't shown on hardware"} {
				if strings.Contains(notes, want) != (tc.shown == growthFromZero) {
					t.Errorf("the release notes say %q, want %q in them = %t", notes, want, tc.shown == growthFromZero)
				}
			}
		})
	}
}

func TestTheProofTakesAGrowthFromZeroOnlyWithOneWorkerAtMost(t *testing.T) {
	t.Parallel()
	step, sweep := fixtureStep(stepRest), fixtureStep(stepSweep)
	for _, tc := range []struct {
		shown   string
		maximum int64
		growth  string
		want    string
	}{
		{growthBeside, 0, proofPassed, ""},
		{growthFromZero, 1, proofPassed, ""},
		{growthFromZero, 0, proofPassed, "one worker at most"},
		{growthFromZero, 2, proofPassed, "one worker at most"},
		{growthBeside, 1, proofPassed, "which worker growth"},
		{"", 0, proofPassed, "which worker growth"},
		{"2 to 3", 0, proofPassed, "which worker growth"},
		{growthFromZero, 1, "", "lacks a pass"},
		{growthFromZero, 1, proofFailed, "lacks a pass"},
	} {
		row := releaseProofRow{releaseStep: step, Status: proofPassed, PoolGrowth: tc.growth, GrowthShown: tc.shown, ClearedTaint: taintStayedAway, WorkerMaximum: tc.maximum, ClusterTypeUpgrade: proofPassed, FakeDrift: proofPassed}
		receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
		err := verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("growth %q, %q with a maximum of %d: %v, want %q", tc.growth, tc.shown, tc.maximum, err, tc.want)
		}
	}
}

// oneWorkerCatalog is a quota API that also serves a type with a small worker pool.
func oneWorkerCatalog(t *testing.T, least, most int) http.Handler {
	t.Helper()
	quota := hardwareQuotaHTTP(t, "3")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/region-a/compute/cluster-types/one-worker" {
			quota.ServeHTTP(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"one-worker","status":"available","nodePools":[
			{"id":"control-plane","role":"control-plane","nodeCountMin":1,"nodeCountMax":1,"nodeCountDefault":1,"machineType":"/machine-types/gpu"},
			{"id":"workers","role":"worker","nodeCountMin":%d,"nodeCountMax":%d,"nodeCountDefault":1,"machineType":"/machine-types/gpu"}]}`, least, most)
	})
}

func TestRestFitsATypeWithOneWorkerAtMost(t *testing.T) {
	for _, tc := range []struct {
		least, most int
		want        string
	}{
		{0, 1, ""},
		{0, 2, ""},
		{1, 1, "cannot grow within its bounds"},
	} {
		t.Run(fmt.Sprintf("%d to %d", tc.least, tc.most), func(t *testing.T) {
			d := hardwarePlatformDriverWithCatalogs(t, oneWorkerCatalog(t, tc.least, tc.most), 0, platformEmptyShareTypePage)
			d.do["REAL_API_CLUSTER_TYPE"] = "one-worker"
			for _, step := range []string{stepPreflight, stepRest} {
				machines := machineCounts{}
				nodes, err := d.stepNodes(t.Context(), step, machines)
				if tc.want != "" {
					if err == nil || !strings.Contains(err.Error(), tc.want) {
						t.Errorf("%s: %d nodes, %v, want %q", step, nodes, err, tc.want)
					}
				} else if err != nil || nodes != mostServers || machines["gpu"] != mostServers {
					t.Errorf("%s: %d nodes on %v, %v, want %d", step, nodes, machines, err, mostServers)
				}
			}
		})
	}
}
