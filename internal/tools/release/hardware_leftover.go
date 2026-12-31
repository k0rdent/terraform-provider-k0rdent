package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// errHardwareLeftover means a cluster may remain after a failure. Block new
// cases because its servers may still count against quota.
var errHardwareLeftover = errors.New("something may be left on the platform")

// leftoverMarkers are what the tests and walkthroughs say when a cleanup failed,
// or when a create may be missing from what the sweep can delete.
var leftoverMarkers = []string{
	"cleanup didn't remove", "cleanup stopped because UID changed", "cleanup refused unowned UID",
	realapi.LostCreate, "may still be there", "a leftover may remain", "is still there after a destroy",
	"FAIL cleanup ", "panic: test timed out after", "the cleanup destroy FAILED", "the landscape still has, named for this run",
	realapi.NothingDestroyed,
}

// leftoverIn reads a failed step's log for a cleanup that failed too.
func leftoverIn(log io.ReadSeeker) error {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := strings.Join(strings.Fields(lines.Text()), " ")
		if slices.ContainsFunc(leftoverMarkers, func(marker string) bool { return strings.Contains(line, strings.TrimSpace(marker)) }) {
			return fmt.Errorf("%w: %s", errHardwareLeftover, line[:min(len(line), 300)])
		}
	}
	return lines.Err()
}
