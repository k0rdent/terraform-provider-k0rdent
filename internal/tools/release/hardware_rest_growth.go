package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// The growths that can stand for testmatrix.HardwarePoolGrowth. A cluster type
// whose worker pools hold one node can only show the second.
const (
	growthBeside   = "1 to 2"
	growthFromZero = "0 to 1"
)

var grownWorker = regexp.MustCompile(`^PASS\s+` + regexp.QuoteMeta(testmatrix.HardwarePoolGrowth) + `\s.* grew from (\d+ to \d+) with `)

// growthShown is which growth rest's log reports, or "" without a known one. A
// growth from zero counts only if the catalog leaves no room for a second worker.
func (d *hardwareReleaseDriver) growthShown(ctx context.Context, log io.ReadSeeker) (string, error) {
	shown, err := loggedGrowth(log)
	if err != nil || shown != growthFromZero {
		return shown, err
	}
	pools, err := d.clusterPools(ctx, d.do["REAL_API_CLUSTER_TYPE"])
	if err != nil {
		return "", err
	}
	for _, pool := range pools {
		if pool.Role == k0rdent.NodePoolRoleWorker && (pool.NodeCountMax == nil || *pool.NodeCountMax > 1) {
			return "", fmt.Errorf("rest grew a worker pool from %s, and pool %s has room for a second worker", growthFromZero, pool.Id)
		}
	}
	return shown, nil
}

func (r releaseProofRow) verifyGrowthShown() error {
	switch {
	case r.GrowthShown == growthBeside && r.WorkerMaximum == 0, r.GrowthShown == growthFromZero && r.WorkerMaximum == 1:
		return nil
	case r.GrowthShown == growthFromZero:
		return fmt.Errorf("hardware receipt shows worker growth from %s, which needs a cluster type with one worker at most. It says %d", growthFromZero, r.WorkerMaximum)
	default:
		return fmt.Errorf("hardware receipt doesn't say which worker growth it shows. It says %q", r.GrowthShown)
	}
}

func loggedGrowth(log io.ReadSeeker) (string, error) {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		if m := grownWorker.FindStringSubmatch(strings.TrimSpace(lines.Text())); m != nil && (m[1] == growthBeside || m[1] == growthFromZero) {
			return m[1], nil
		}
	}
	return "", lines.Err()
}

func (r releaseReceipt) growthNotes() string {
	if !slices.ContainsFunc(r.Steps, func(row releaseProofRow) bool { return row.Step == stepRest && row.GrowthShown == growthFromZero }) {
		return ""
	}
	return "## Worker growth on hardware: 0 to 1\n\nThe cluster type on the test landscape allows one worker at most, so its pool grew from zero to one. " +
		"The new Node had the pool's labels and taints. Adding a worker beside a running one, 1 to 2, wasn't shown on hardware.\n\n"
}
