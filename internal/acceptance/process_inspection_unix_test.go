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
	out, err := exec.Command("pgrep", "-g", strconv.Itoa(pgid)).Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && exited.ExitCode() == 1 && len(strings.TrimSpace(string(out))) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("list process group %d: %w", pgid, err)
	}
	var pids []int
	for line := range strings.Lines(strings.TrimSpace(string(out))) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pid, err := strconv.Atoi(line)
		if err != nil {
			return nil, fmt.Errorf("parse process group %d member %q: %w", pgid, line, err)
		}
		stat, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
		if err != nil {
			var exited *exec.ExitError
			if errors.As(err, &exited) && exited.ExitCode() == 1 && len(strings.TrimSpace(string(stat))) == 0 {
				continue
			}
			return nil, fmt.Errorf("check process group %d member %d: %w", pgid, pid, err)
		}
		// Orphaned Linux providers can remain zombies until init reaps them.
		if strings.HasPrefix(strings.TrimSpace(string(stat)), "Z") {
			continue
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
