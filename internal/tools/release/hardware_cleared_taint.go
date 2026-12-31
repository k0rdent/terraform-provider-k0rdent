package main

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// Outcomes of the hardware walkthrough's check after clearing a pool taint from a Node.
const (
	taintStayedAway = "stayed-away"
	// taintPutBack means the taint reappeared before Terraform started the pool change.
	taintPutBack = "put-back-by-platform"
	// taintUnproven means the watch couldn't establish whether the taint stayed away.
	taintUnproven = "not-proven"
)

var clearedTaintResult = strings.TrimPrefix("real/"+realapi.ClearedTaintStep, restPoolPrefix)

func loggedClearedTaint(log io.ReadSeeker) (string, error) {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		fields := strings.Fields(lines.Text())
		if len(fields) < 2 || fields[1] != "real/"+realapi.ClearedTaintStep {
			continue
		}
		switch fields[0] {
		case "PASS":
			return taintStayedAway, nil
		case realapi.PlatformResult:
			if strings.Contains(lines.Text(), " "+realapi.ClearedTaintPutBack) {
				return taintPutBack, nil
			}
			return taintUnproven, nil
		}
	}
	return "", lines.Err()
}

func (r releaseProofRow) verifyClearedTaint() error {
	if !slices.Contains([]string{taintStayedAway, taintPutBack, taintUnproven}, r.ClearedTaint) {
		return fmt.Errorf("hardware receipt doesn't say whether a cleared taint stayed off its Node. It says %q", r.ClearedTaint)
	}
	return nil
}

func (r releaseReceipt) clearedTaintNotes() string {
	saw := ""
	for _, row := range r.Steps {
		if row.Step == stepRest {
			saw = row.ClearedTaint
		}
	}
	switch saw {
	case taintPutBack:
		return "## Cleared taints come back on the tested platform\n\nThe test cleared a pool taint from a running Node, as a controller does with a startup taint. " +
			"The platform put it back before Terraform changed anything. On this platform, a taint in a pool's `taints` can't be cleared for good on the Node.\n\n"
	case taintUnproven:
		return "## Cleared taints not proven on hardware\n\nThe test cleared a pool taint from a running Node, as a controller does with a startup taint. " +
			"It couldn't show whether the taint stays away when Terraform changes the pool.\n\n"
	}
	return ""
}
