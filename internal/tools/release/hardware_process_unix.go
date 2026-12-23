//go:build unix && !aix && !solaris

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
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.OpenFile("hardware.lock", os.O_CREATE|os.O_RDWR|hardwareJournalNoFollow, 0o600)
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
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var result error
	running := true
	for {
		select {
		case result = <-done:
			done = nil
			if !running {
				return errors.Join(ctx.Err(), interrupt, result)
			}
		case <-ticker.C:
			err := syscall.Kill(-group, 0)
			running = err == nil || !errors.Is(err, syscall.ESRCH)
			if !running && done == nil {
				return errors.Join(ctx.Err(), interrupt, result)
			}
		case <-timer.C:
			kill := hardwareSignal(group, syscall.SIGKILL)
			if done != nil {
				result = <-done
			}
			return errors.Join(ctx.Err(), interrupt, result, kill)
		}
	}
}

func hardwareSignal(group int, signal syscall.Signal) error {
	if err := syscall.Kill(-group, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
