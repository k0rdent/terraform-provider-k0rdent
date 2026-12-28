//go:build !unix || aix || solaris

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

const hardwareJournalNoFollow = 0

var errHardwarePlatform = errors.New("release hardware checks are unsupported on this platform")

func lockHardwareDirectory(string) (*os.File, error)                     { return nil, errHardwarePlatform }
func runHardwareProcess(context.Context, *exec.Cmd, time.Duration) error { return errHardwarePlatform }

func hardwareGroupAlive(int) bool                { return true }
func hardwareChildrenAlive(string) (bool, error) { return false, errHardwarePlatform }
func runTrackedProcess(context.Context, *exec.Cmd, string, func(int) error) error {
	return errHardwarePlatform
}
