//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const hardwareJournalNoFollow = syscall.O_NOFOLLOW

func lockHardwareDirectory(dir string) (*os.File, error) {
	file, err := os.OpenFile(dir+"/hardware.lock", os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // in the operator's local proof directory
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock hardware proof directory: %w", err), file.Close())
	}
	return file, nil
}

func runHardwareProcess(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return interruptHardwareProcess(ctx, cmd.Process.Pid, done, grace)
	}
}

func interruptHardwareProcess(ctx context.Context, group int, done <-chan error, grace time.Duration) error {
	interrupt := hardwareSignal(group, syscall.SIGINT)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	var result error
	select {
	case result = <-done:
	case <-timer.C:
		result = errors.Join(hardwareSignal(group, syscall.SIGKILL), <-done)
	}
	return errors.Join(ctx.Err(), interrupt, result, hardwareSignal(group, syscall.SIGKILL))
}

func hardwareSignal(group int, signal syscall.Signal) error {
	if err := syscall.Kill(-group, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
