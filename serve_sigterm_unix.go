//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"
)

const orphanCheckInterval = 250 * time.Millisecond

// surviveSIGTERM leaves the provider's end to the CLI that started it. A
// SIGTERM often goes to the whole process group, as timeout(1) and systemd
// send it. The CLI then stops the run in order, and needs the provider alive
// to learn what it created. go-plugin does the same for SIGINT.
//
// Once the CLI is gone nothing else would end the provider, so a SIGTERM
// then, or an earlier one, still does.
func surviveSIGTERM() {
	cli := os.Getppid()
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	go func() {
		<-terminated
		check := time.NewTicker(orphanCheckInterval)
		for os.Getppid() == cli {
			<-check.C
		}
		os.Exit(128 + int(syscall.SIGTERM))
	}()
}
