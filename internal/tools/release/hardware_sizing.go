package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// pinnedClusterVersion makes the examples create a certain version of a cluster
// type. One value can't fit the cluster types of all steps.
const pinnedClusterVersion = "TF_VAR_cluster_type_version"

// stillFits reads the cluster type again right before a step creates from it. The
// step was sized when the run began, and a version published since then can start
// with more servers.
func (d *hardwareReleaseDriver) stillFits(ctx context.Context, step string, peak int64) error {
	if step == stepPreflight || step == stepRest {
		return nil // they plan from the current version within the budget they get
	}
	now := hardwareReleaseDriver{do: d.do, api: d.api}
	nodes, err := now.otherNodes(ctx, step, nil)
	if err == nil && isUpgradeStep(step) {
		_, nodes, err = now.upgradePhases(ctx, step, nil, nil)
	}
	if err != nil {
		return fmt.Errorf("size %s again: %w", step, err)
	}
	if nodes > peak {
		return fmt.Errorf("%w: the cluster type's current version needs %d nodes for %s, and the run set aside %d", errHardwareCapacityInsufficient, nodes, step, peak)
	}
	return nil
}

var (
	noRoom     = regexp.MustCompile(`no room for [0-9]+ more servers after `)
	followedOn = regexp.MustCompile(`because .+ didn't pass`)
)

// onlyLacksServers is errHardwareCapacityInsufficient if the walkthrough failed
// for want of free servers and nothing else. That step waits for hardware. It
// hasn't passed, and any other failure in the log stays a failure.
func onlyLacksServers(log io.ReadSeeker) error {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var short string
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		switch {
		case !strings.HasPrefix(line, "FAIL"):
		case noRoom.MatchString(line):
			short = line
		case !followedOn.MatchString(line):
			return nil
		}
	}
	if err := lines.Err(); err != nil || short == "" {
		return err
	}
	return fmt.Errorf("%w: %s", errHardwareCapacityInsufficient, short)
}
