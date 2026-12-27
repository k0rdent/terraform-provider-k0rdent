package acceptance

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// XNU's SZOMB process state marks exited processes awaiting reaping.
const darwinZombie = 5

func interruptedReplacementProcessGroupPIDs(pgid int) ([]int, error) {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, fmt.Errorf("list process group %d: %w", pgid, err)
	}
	var pids []int
	for _, member := range members {
		if member.Proc.P_stat != darwinZombie {
			pids = append(pids, int(member.Proc.P_pid))
		}
	}
	slices.Sort(pids)
	return pids, nil
}

func acceptanceProcessZombie(pid int) (bool, error) {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	return len(members) == 1 && members[0].Proc.P_stat == darwinZombie, err
}

// Capture the installed provider's PID before killing its parent CLI.
func pipelineProviderChildren(runnerPID int) ([]int, error) {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", runnerPID)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, member := range members {
		if int(member.Eproc.Ppid) != runnerPID || member.Proc.P_stat == darwinZombie {
			continue
		}
		pid := int(member.Proc.P_pid)
		args, err := unix.SysctlRaw("kern.procargs2", pid)
		if err != nil {
			return nil, fmt.Errorf("inspect provider candidate %d: %w", pid, err)
		}
		// Darwin returns a 32-bit argument count followed by the executable
		// path and a null terminator.
		if len(args) <= 4 {
			return nil, fmt.Errorf("process %d returned no executable path", pid)
		}
		executable, _, found := bytes.Cut(args[4:], []byte{0})
		if !found {
			return nil, fmt.Errorf("process %d returned an unterminated executable path", pid)
		}
		if strings.HasPrefix(filepath.Base(string(executable)), "terraform-provider-"+provider.ProviderTypeName+"_") {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
