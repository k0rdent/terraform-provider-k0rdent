package main

import (
	"testing"
	"testing/fstest"
)

func TestDigestChangesWithProducts(t *testing.T) {
	tree := fstest.MapFS{
		"ci/measure/README.md": {Data: []byte("method")},
		"go.mod":               {Data: []byte("module example.com/fixture\n\ngo 1.26.0\n")},
		"Makefile":             {Data: []byte("GOLANGCI_LINT_VERSION ?= v2.13.2\n")},
	}
	digest := func(products string) string {
		t.Helper()
		m, err := readMethod(tree, []byte(products))
		if err != nil {
			t.Fatal(err)
		}
		return m.digest()
	}
	if digest("provider main.go\n") == digest("sdk main.go\n") {
		t.Fatal("method digest ignored a products change")
	}
}

func TestDigestChangesWithQltyThresholds(t *testing.T) {
	m := method{inputs: make(map[string][]byte), qlty: defaultQltyThresholds()}
	original := m.digest()
	for i, name := range qltyMeasures {
		t.Run(name, func(t *testing.T) {
			changed := m
			changed.qlty[i]++
			if changed.digest() == original {
				t.Fatalf("method digest ignored the %s threshold", name)
			}
		})
	}
}
