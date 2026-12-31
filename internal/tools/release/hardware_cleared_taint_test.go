package main

import (
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestTheReceiptSaysWhetherAClearedTaintStayedAway(t *testing.T) {
	const line = "PASS real/full-everything-pool-cleared-taint\n"
	const update = "PASS real/full-everything-pool-update-nodes\n"
	note := func(said string) string {
		return "NOTE real/full-everything-pool-cleared-taint " + said + " more words\n"
	}
	step, sweep := fixtureStep(stepRest), fixtureStep(stepSweep)
	for _, tc := range []struct {
		name, log, want, fails string
	}{
		{"stayed away", restPassLog, taintStayedAway, ""},
		{"put back", strings.Replace(restPassLog, line, note(realapi.ClearedTaintPutBack), 1), taintPutBack, ""},
		{"not proven", strings.Replace(restPassLog, line, note(realapi.ClearedTaintUnproven), 1), taintUnproven, ""},
		{"came back with the change", strings.Replace(restPassLog, line, strings.Replace(line, "PASS", "FAIL", 1), 1), "", "did not pass"},
		{"not checked", strings.Replace(restPassLog, line, "", 1), "", "lacks hardware pool results"},
		{"a note on another step", strings.Replace(restPassLog, update, strings.Replace(update, "PASS", "NOTE", 1), 1), taintStayedAway, "lacks hardware pool results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+tc.log+"END\n")
			row, err := runHardwareStep(t.Context(), d, step)
			if (err == nil) != (tc.fails == "") || err != nil && !strings.Contains(err.Error(), tc.fails) || row.ClearedTaint != tc.want {
				t.Fatalf("row %+v, %v, want %q and error %q", row, err, tc.want, tc.fails)
			}
			if entry := d.journalEntry(row, nil); entry.ClearedTaint != tc.want {
				t.Errorf("the journal says %q, want %q", entry.ClearedTaint, tc.want)
			}
			if err != nil {
				return
			}
			receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
			if err := verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true); err != nil {
				t.Error(err)
			}
			for heading, want := range map[string]string{"Cleared taints come back": taintPutBack, "Cleared taints not proven": taintUnproven} {
				if said := strings.Contains(receipt.releaseNotes(), heading); said != (tc.want == want) {
					t.Errorf("the release notes say %q = %t with %s", heading, said, tc.want)
				}
			}
			receipt.Steps[0].ClearedTaint = ""
			if err := verifyHardwareReceipt(receipt, []releaseStep{step, sweep}, "", "", true); err == nil {
				t.Error("a receipt without the cleared taint passed")
			}
		})
	}
}
