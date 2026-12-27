package main

import (
	"strings"
	"testing"
)

func TestBuildCheckReportsBothSidesOfOwnership(t *testing.T) {
	dir := checkoutFixture(t, map[string]string{
		"go.mod":                  "module example.com/fixture\n\ngo 1.26.0\n",
		"main.go":                 "package main\nimport _ \"example.com/fixture/linked\"\nfunc main() {}\n",
		"linked/api.go":           "package linked\n",
		"unused/api.go":           "package unused\n",
		"sdkonly/api.go":          "package sdkonly\n",
		"testonly/helper_test.go": "package testonly\n",
	})
	const products = "meta go.mod\nprovider main.go\ndev-tools linked/**\nprovider unused/**\nsdk sdkonly/**\nprovider testonly/**\n"
	owners, err := ownership(dir, []byte(products))
	if err != nil {
		t.Fatal(err)
	}
	err = checkBuild(dir, "local", owners)
	if err == nil {
		t.Fatal("build ownership check passed")
	}
	for _, want := range []string{"linked/api.go", "unused/api.go"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("build error %q did not include %s", err, want)
		}
	}
	if strings.Contains(err.Error(), "sdkonly") {
		t.Errorf("build check refused an SDK package the provider does not link: %s", err)
	}
	if strings.Contains(err.Error(), "helper_test.go") {
		t.Errorf("build check considered a test file: %s", err)
	}
}
