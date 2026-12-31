package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const hardwareBootID = "/proc/sys/kernel/random/boot_id"

func hardwareGroupBirth(group int) (string, error) {
	boot, err := os.ReadFile(hardwareBootID)
	if err != nil {
		return "", err
	}
	return hardwareProcessBirth(group, strings.TrimSpace(string(boot)))
}

func hardwareProcessBirth(group int, boot string) (string, error) {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(group), "stat"))
	if err != nil {
		return "", err
	}
	// The process name can contain spaces and parentheses. The fields after
	// its closing parenthesis begin at field 3, and start time is field 22.
	fields := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	if len(fields) < 20 {
		return "", errors.New("could not read the hardware process start time")
	}
	return boot + ":" + fields[19], nil
}

func hardwareGroupMatches(group int, birth string) bool {
	boot, err := os.ReadFile(hardwareBootID)
	if err != nil {
		return true
	}
	currentBoot := strings.TrimSpace(string(boot))
	previousBoot, _, _ := strings.Cut(birth, ":")
	if previousBoot != currentBoot {
		return false
	}
	// A group can still contain children after its leader exits.
	current, err := hardwareProcessBirth(group, currentBoot)
	return err != nil || current == birth
}

func detachedHardwareChildPID(lock *os.File) (int, error) {
	marker, err := hardwareChildMarker(lock)
	if err != nil {
		return 0, err
	}
	processes, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	for _, process := range processes {
		pid, err := strconv.Atoi(process.Name())
		if err != nil {
			continue
		}
		environment, err := os.ReadFile(filepath.Join("/proc", process.Name(), "environ"))
		if err != nil {
			continue
		}
		for entry := range bytes.SplitSeq(environment, []byte{0}) {
			if string(entry) == marker {
				return pid, nil
			}
		}
	}
	return 0, nil
}
