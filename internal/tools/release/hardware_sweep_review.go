package main

import (
	"maps"
	"path/filepath"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func reviewHardwareSweep(args []string, e env, stdout, stderr *cliout.Writer) int {
	list := realapi.SweepList{Path: e[realapi.HardwareSweepNames], Run: e[realapi.HardwareSweepRun], Endpoint: e["K0RDENT_ENDPOINT"]}
	switch len(args) {
	case 0:
		pending, err := realapi.PendingSweepCreates(list)
		if err != nil {
			stderr.Printf("read pending creates: %v\n", err)
			return 1
		}
		for _, key := range slices.Sorted(maps.Keys(pending)) {
			stdout.Printf("%s\t%s\n", key, pending[key])
		}
	case 2:
		if err := reviewStoppedSweep(list, args[0], args[1]); err != nil {
			stderr.Printf("record create review: %v\n", err)
			return 1
		}
	default:
		stderr.Println("usage: release hardware-sweep-review [RECEIPT AUDIT-EVIDENCE]")
		return 2
	}
	return 0
}

func reviewStoppedSweep(list realapi.SweepList, receipt, evidence string) error {
	if _, err := realapi.PendingSweepCreates(list); err != nil {
		return err
	}
	dir := filepath.Dir(list.Path)
	lock, err := lockHardwareDirectory(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := (&hardwareReleaseDriver{directory: dir}).childrenGone(); err != nil {
		return err
	}
	return realapi.RecordSweepCreateReview(list, receipt, evidence)
}
