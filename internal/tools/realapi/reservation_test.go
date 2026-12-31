package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFreeServersReadsTheReservationWithoutPrometheus(t *testing.T) {
	dir := t.TempDir()
	const output = `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[{"kind":"Machine","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"name":"worker"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},"phase":"Ready"}}]}`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\nprintf '%s\\n' '"+output+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"PATH":                     dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"REAL_API_CAPACITY_SOURCE": "org-machines", "REAL_API_KUBE_CONTEXT": "fixture",
		"REAL_API_ORGANIZATION_ID": "org-a", "REAL_API_NODE_BUDGET": "3",
		"K0RDENT_REGION": "region-a", capacityPools: "nico/gpu=2", capacityURL: "",
	} {
		t.Setenv(key, value)
	}
	read := freeServers()
	if read == nil {
		t.Fatal("missing reserved capacity reader")
	}
	got, err := read(t.Context())
	if err != nil || got != 1 {
		t.Fatalf("free = %d, %v, want one", got, err)
	}
}
