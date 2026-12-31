package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// The live storage command prints this diagnostic when it sees the same volume
// after deleting its claim. Keep the names of the volume and its backing store.
var storageReclaimDiagnostic = regexp.MustCompile(`^\s*✗ (persistent volume "(?:[^"\\]|\\.)+" still exists after the claim was deleted\. Check .+ in the storage system): `)

// The storage example's only platform resource is its cluster. Kubernetes
// provisions the volume, whose identity is outside the platform sweep's list.
func (d *hardwareReleaseDriver) storageVolumeFailure(ctx context.Context, log io.ReadSeeker, cause, failure error) error {
	detail, err := storageVolumeIn(log)
	if err != nil {
		return fmt.Errorf("%w: can't read storage cleanup: %w", errHardwareLeftover, err)
	}
	if detail == "" {
		return nil
	}
	if ctx.Err() == nil && ordinaryHardwareExit(cause) && !errors.Is(failure, errHardwareLeftover) &&
		!errors.Is(failure, errQuotaRefused) && d.confirmCreatedClustersGone(ctx) {
		return fmt.Errorf("%w: %s", errStorageVolumeLeftover, detail)
	}
	return fmt.Errorf("%w: %s", errHardwareLeftover, detail)
}

func storageVolumeIn(log io.ReadSeeker) (detail string, err error) {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		if match := storageReclaimDiagnostic.FindStringSubmatch(lines.Text()); match != nil {
			detail = match[1]
		}
	}
	return detail, lines.Err()
}
