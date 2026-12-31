package acceptance

import (
	"context"
	"errors"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
)

const cleanupCreateLimit = hardwareturn.CreateLimit

// errLeftCreating ends a cleanup without a delete. A cluster that's deleted while
// it's creating can take its server with it, and a leftover can be deleted later.
var errLeftCreating = errors.New("it may still be creating or updating, so it was left alone. Deleted now, it can take its server with it. Delete it once it's active or failed")

// cleanupCreateDeadline is when cleanup stops waiting for a create, so that it
// still has time to delete a cluster that settled late.
func cleanupCreateDeadline(deadline time.Time) time.Time {
	left := time.Until(deadline)
	return time.Now().Add(min(cleanupCreateLimit, left-min(30*time.Minute, left/2)))
}

// cleanupReader waits for an owned hardware cluster to settle before each write.
// Every wait shares one deadline so a later update can't extend the cleanup.
func (p *pipelineRun) cleanupReader(ctx context.Context, uid string) func() (*pipelineCluster, error) {
	read := func() (*pipelineCluster, error) { return p.readUntilDeadline(ctx) }
	if p.deleteWhileCreating || !pipelineOnHardware() {
		return read
	}
	deadline := time.Now().Add(cleanupCreateLimit)
	if end, bounded := ctx.Deadline(); bounded {
		deadline = cleanupCreateDeadline(end)
	}
	return func() (*pipelineCluster, error) {
		row, err := read()
		if err != nil || !cleanupBlockedUID(row, uid) {
			return row, err
		}
		if !time.Now().Before(deadline) {
			return row, errLeftCreating
		}
		waiting, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		row, err = p.waitCleanupCreate(waiting, row, p.deletePollInterval())
		if waiting.Err() != context.DeadlineExceeded || !cleanupBlockedUID(row, uid) {
			return row, err
		}
		// Read again before writing in case the cluster changed at the deadline.
		row, err = read()
		if err == nil && cleanupBlockedUID(row, uid) {
			err = errLeftCreating
		}
		return row, err
	}
}

func cleanupBlockedUID(row *pipelineCluster, uid string) bool {
	return row != nil && row.UID == uid && hardwareturn.CleanupBlocked(row.State)
}

// refusedReadLimit is how many reads in a row may fail before the wait gives up.
// The platform refuses a single read now and then.
const refusedReadLimit = 5

// waitCleanupCreate keeps the last busy row when it gives up.
func (p *pipelineRun) waitCleanupCreate(ctx context.Context, row *pipelineCluster, pause time.Duration) (*pipelineCluster, error) {
	uid, refused := row.UID, 0
	for cleanupBlockedUID(row, uid) {
		if err := waitCleanupPoll(ctx, pause); err != nil {
			return row, err
		}
		next, err := p.readUntilDeadline(ctx)
		switch {
		case err == nil:
			row, refused = next, 0
		case ctx.Err() != nil || refused+1 == refusedReadLimit:
			return row, err
		default:
			refused++
			p.t.Logf("cleanup will read %s again after a refused read: %v", p.path, err)
		}
	}
	return row, nil
}
