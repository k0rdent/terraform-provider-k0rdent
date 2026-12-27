package main

import (
	"os"
	"testing"
)

func TestTheModelsMatchTheCode(t *testing.T) {
	t.Chdir("../..")
	if err := check(); err != nil {
		t.Fatal(err)
	}
}

func TestResourceDispatchIsMapped(t *testing.T) {
	t.Chdir("../..")
	rowsByModel, err := loadMapping(os.DirFS("."))
	if err != nil {
		t.Fatal(err)
	}
	const (
		dispatch = "scopedOps.runCreate"
		request  = "stateKind.newCreate"
	)
	for model, required := range map[string][]string{
		"ClusterCreate": {dispatch, request, "recordOptIn",
			"decodeModel", "clusterResource.createScoped"},
		"PoolScale": {dispatch, request, "recordOptIn",
			"decodeChange", "decodeModel", "recordUpdatedOptIn", "instanceGroupResource.createScoped",
			"lookupCreate", "namedCreateLookup",
			"managedWrite", "ownershipGate",
			"scopedDelete", "scopedOps.Delete", "instanceGroupResource.Delete"},
	} {
		mapped := make(map[string]bool)
		for _, row := range rowsByModel[model] {
			for _, anchor := range row.Code {
				mapped[anchor] = true
			}
		}
		for _, suffix := range required {
			anchor := "internal/provider#" + suffix
			if !mapped[anchor] {
				t.Errorf("%s omits %s", model, anchor)
				continue
			}
		}
	}
}
