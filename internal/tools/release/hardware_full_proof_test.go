package main

import (
	"regexp"
	"strings"
	"testing"
)

func TestHardwareRestRequiresPeeringAndCatalogProof(t *testing.T) {
	for _, proof := range []string{"peering-connectivity", "catalog-content"} {
		t.Run(proof, func(t *testing.T) {
			d := hardwarePlatformDriver(t, 3, 0)
			log := regexp.MustCompile("(?m)^PASS real/full-everything-"+proof+"( .*)?\n").ReplaceAllString(restPassLog, "")
			evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+log+"END\n")
			row, err := runHardwareStep(t.Context(), d, fixtureStep(stepRest))
			t.Logf("without %s: status %s, error %v", proof, row.Status, err)
			if err == nil || !strings.Contains(err.Error(), proof) || row.Status == proofPassed || row.WaitingForHardware {
				t.Fatalf("the release accepted rest without %s: %+v, %v", proof, row, err)
			}
		})
	}
}
