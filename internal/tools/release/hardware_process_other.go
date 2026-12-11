//go:build !unix

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

var errHardwarePlatform = errors.New("release hardware checks require a Unix host")

func lockHardwareDirectory(string) (*os.File, error)                     { return nil, errHardwarePlatform }
func runHardwareProcess(context.Context, *exec.Cmd, time.Duration) error { return errHardwarePlatform }
