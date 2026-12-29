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

func openChildLock(dir string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.OpenFile("children.lock", os.O_CREATE|os.O_RDWR|hardwareJournalNoFollow, 0o600)
}

// hardwareChildrenAlive is whether anything that a step of this proof directory
// started still runs, in whatever process group.
func hardwareChildrenAlive(dir string) (bool, error) {
	lock, err := openChildLock(dir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func runHardwareProcess(ctx context.Context, cmd *exec.Cmd, grace time.Duration) error {
	return startHardwareProcess(ctx, cmd, grace, nil)
}
func startHardwareProcess(ctx context.Context, cmd *exec.Cmd, grace time.Duration, started func(int) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	if started != nil {
		if err := started(cmd.Process.Pid); err != nil {
			return errors.Join(err, cmd.Process.Kill(), cmd.Wait())
		}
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

func hardwareGroupAlive(group int) bool {
	return !errors.Is(syscall.Kill(-group, 0), syscall.ESRCH)
}

// runTrackedProcess starts Make through a shell that can't exec Make until the
// runner saves the process group ID. If the runner exits first, the pipe closes
// and the shell exits without starting Make.
//
// Processes that inherit Make's child lock keep the proof directory in use even
// if they run in a separate process group.
func runTrackedProcess(ctx context.Context, cmd *exec.Cmd, dir string, save func(int) error) error {
	lock, err := openChildLock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock for the hardware children: %w", err)
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	child := exec.Command("/bin/sh", "-c", `read -r start && exec "$@"`, "hardware")
	child.Args = append(child.Args, cmd.Path)
	child.Args = append(child.Args, cmd.Args[1:]...)
	child.Env, child.Stdin, child.Stdout, child.Stderr = cmd.Env, reader, cmd.Stdout, cmd.Stderr
	child.ExtraFiles = []*os.File{lock}
	return startHardwareProcess(ctx, child, hardwareInterruptGrace, func(group int) error {
		if err := save(group); err != nil {
			return err
		}
		_, err := writer.WriteString("start\n")
		return err
	})
}
