package main

import "testing"

func TestScannerPins(t *testing.T) {
	t.Parallel()
	if pkg, err := installPackage(vulnPackage, "v1.2.3-rc.1"); err != nil || pkg != vulnPackage+"@v1.2.3-rc.1" {
		t.Fatalf("installPackage = %q, %v", pkg, err)
	}
	for _, version := range []string{"latest", "v1", "v1.2", "v1.2.3 extra"} {
		if _, err := installPackage(vulnPackage, version); err == nil {
			t.Errorf("accepted scanner version %q", version)
		}
	}
	for _, url := range []string{"http://vuln.go.dev", "https://", "https://user@example.invalid", "https://example.invalid?q=1"} {
		if err := validateVulnerabilityDB(url); err == nil {
			t.Errorf("accepted vulnerability DB %q", url)
		}
	}
	if err := validateVulnerabilityDB("https://vuln.go.dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := (installedScanner{name: "unexpected"}).sourceArgs(); err == nil {
		t.Fatal("accepted an unsupported source scanner")
	}
}
