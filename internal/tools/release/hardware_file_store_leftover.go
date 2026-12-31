package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

var errWalkthroughFileStore = errors.New("the walkthrough file store failed")

// A child reports this only after inspecting all its failures and reading the
// server holders. A quota refusal in a confirmed file store diagnostic is
// storage quota. The scheduler still checks node quota and free servers.
func walkthroughFileStoreFailure(ctx context.Context, log io.ReadSeeker, cause, failure error) error {
	if ctx.Err() != nil || !ordinaryHardwareExit(cause) {
		return failure
	}
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return errors.Join(failure, errHardwareLeftover, err)
	}
	var detail string
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		line := lines.Text()
		switch {
		case strings.Contains(line, realapi.LostCreate), strings.Contains(line, realapi.NothingDestroyed),
			strings.Contains(line, realapi.WalkthroughCleanupUnconfirmed), strings.Contains(line, "TERRAFORM CRASH"),
			strings.Contains(line, "panic: test timed out after"):
			return errors.Join(failure, errHardwareLeftover)
		case strings.HasPrefix(line, realapi.WalkthroughFileStoreFailure):
			detail = strings.TrimPrefix(line, realapi.WalkthroughFileStoreFailure)
		}
	}
	if err := lines.Err(); err != nil {
		return errors.Join(failure, errHardwareLeftover, err)
	}
	if detail == "" {
		return nil
	}
	return fmt.Errorf("%w: %s: %w", errWalkthroughFileStore, detail, cause)
}

// Confirm the walkthrough's quota release. The normal admission checks then
// measure which cases fit on the free servers.
func (p *hardwarePool) confirmWalkthroughRelease(ctx context.Context) error {
	fmt.Fprintln(p.report, "Waiting for quota after the walkthrough's file store failed.")
	return p.drain(ctx)
}
