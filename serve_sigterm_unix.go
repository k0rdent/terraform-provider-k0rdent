//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"
)

const orphanCheckInterval = 250 * time.Millisecond

// surviveSIGTERM lets the CLI shut down the provider. When timeout(1) or
// systemd signals the whole process group, the CLI needs the provider to report
// which objects it created before shutdown. go-plugin handles SIGINT the same
// way.
//
// After SIGTERM, the provider checks periodically for the CLI's exit. If the
// CLI is already gone, the provider exits immediately.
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
