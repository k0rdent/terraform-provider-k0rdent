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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const hardwareJournalNoFollow = syscall.O_NOFOLLOW

// hardwareLock holds a proof directory. A process that another goroutine is
// starting has a copy of the file until its exec, so closing alone may leave
// the lock held for a moment.
type hardwareLock struct{ file *os.File }

func (l *hardwareLock) Close() error {
	return errors.Join(syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN), l.file.Close())
}

func lockHardwareDirectory(dir string) (*hardwareLock, error) {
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
	return &hardwareLock{file}, nil
}

// hardwareChildStatus reports a held lock or the PID of a child that no longer holds it.
func hardwareChildStatus(dir string) (locked bool, detachedPID int, err error) {
	lock, err := realapi.OpenHardwareChildLock(dir)
	if err != nil {
		return false, 0, err
	}
	err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, 0, lock.Close()
	}
	if err != nil {
		return false, 0, errors.Join(err, lock.Close())
	}
	pid, err := detachedHardwareChildPID(lock)
	return false, pid, errors.Join(err, (&hardwareLock{lock}).Close())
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
func runTrackedProcess(ctx context.Context, cmd *exec.Cmd, dir string, grace time.Duration, save func(int) error) error {
	lock, err := realapi.LockHardwareChildren(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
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
	if err := markHardwareChild(child, lock); err != nil {
		return err
	}
	return startHardwareProcess(ctx, child, grace, func(group int) error {
		if err := save(group); err != nil {
			return err
		}
		_, err := writer.WriteString("start\n")
		return err
	})
}
