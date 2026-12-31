//go:build !linux && !darwin

package main

import (
	"os"
	"os/exec"
)

func hardwareGroupBirth(int) (string, error)         { return "", nil }
func hardwareGroupMatches(int, string) bool          { return true }
func markHardwareChild(*exec.Cmd, *os.File) error    { return nil }
func detachedHardwareChildPID(*os.File) (int, error) { return 0, nil }
