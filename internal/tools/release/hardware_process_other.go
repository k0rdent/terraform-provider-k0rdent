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

type hardwareLock struct{ *os.File }

func lockHardwareDirectory(string) (*hardwareLock, error) { return nil, errHardwarePlatform }

func runHardwareProcess(context.Context, *exec.Cmd, time.Duration) error { return errHardwarePlatform }

func hardwareGroupAlive(int) bool                   { return true }
func hardwareChildStatus(string) (bool, int, error) { return false, 0, errHardwarePlatform }
func runTrackedProcess(context.Context, *exec.Cmd, string, time.Duration, func(int) error) error {
	return errHardwarePlatform
}
