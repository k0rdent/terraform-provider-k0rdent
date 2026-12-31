package main

import (
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestHardwareResumeAllowsReorderingCapacityPools(t *testing.T) {
	const setting = "REAL_API_CAPACITY_POOLS"
	e := env{"K0RDENT_REGION": "region-a", setting: "nico/gpu=3 nico/cpu=2"}
	endpoint := &url.URL{Scheme: "https", Host: "api.example.com"}
	receipt := releaseReceipt{Version: treeReceiptVersion, Environment: proofHardware, Tree: strings.Repeat("a", 40)}
	previous := hardwareProgress{Scope: hardwareScopeWithOrderedPools(e, endpoint), Receipt: receipt}
	d := hardwareReleaseDriver{directory: t.TempDir()}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), previous); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		pools string
		allow bool
	}{
		{"nico/cpu=2  nico/gpu=3", true},
		{"nico/cpu=2 nico/gpu=2", false},
		{"other/cpu=2 nico/gpu=3", false},
	} {
		e[setting] = tc.pools
		d.progress = hardwareProgress{Scope: hardwareScopeWithOrderedPools(e, endpoint), Receipt: receipt}
		err := d.loadProgress()
		if (err == nil) != tc.allow || err != nil && !strings.Contains(err.Error(), "different scope") {
			t.Errorf("resume with %q returned %v, allow = %t", tc.pools, err, tc.allow)
		}
	}

	e[setting] = "nico/gpu=3 nico/cpu=2"
	d.legacyScope = hardwareScope(e, endpoint)
	previous.Scope = d.legacyScope
	d.progress = hardwareProgress{Scope: hardwareScopeWithOrderedPools(e, endpoint), Receipt: receipt}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), previous); err != nil {
		t.Fatal(err)
	}
	if err := d.loadProgress(); err != nil {
		t.Errorf("resume of older progress with its original pool setting returned %v", err)
	}
}
