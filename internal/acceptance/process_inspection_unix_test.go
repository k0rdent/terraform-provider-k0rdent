//go:build unix && !darwin

package acceptance

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func interruptedReplacementProcessGroupPIDs(pgid int) ([]int, error) {
	// Read the group and state together so membership and liveness refer to
	// the same process, even if a process exits while the group is inspected.
	out, err := exec.Command("ps", "-e", "-o", "pid=", "-o", "pgid=", "-o", "stat=").Output()
	if err != nil {
		return nil, fmt.Errorf("list process group %d: %w", pgid, err)
	}
	group := strconv.Itoa(pgid)
	var pids []int
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return nil, fmt.Errorf("parse process group %d listing: unexpected row %q", pgid, line)
		}
		// Orphaned Linux providers can remain zombies until init reaps them.
		if fields[1] != group || strings.HasPrefix(fields[2], "Z") {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("parse process group %d member %q: %w", pgid, fields[0], err)
		}
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids, nil
}

func pipelineProviderChildren(runnerPID int) ([]int, error) {
	out, err := exec.Command("ps", "-eo", "pid=,ppid=,args=").Output()
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		command := strings.Join(fields[2:], " ")
		if pidErr == nil && ppidErr == nil && ppid == runnerPID &&
			strings.Contains(command, "terraform-provider-"+provider.ProviderTypeName+"_") {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func acceptanceProcessZombie(pid int) (bool, error) {
	stat, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && exited.ExitCode() == 1 && len(strings.TrimSpace(string(stat))) == 0 {
			return false, nil
		}
		return false, err
	}
	return strings.HasPrefix(strings.TrimSpace(string(stat)), "Z"), nil
}
