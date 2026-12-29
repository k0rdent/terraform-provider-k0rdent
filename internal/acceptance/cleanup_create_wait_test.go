package acceptance

import (
	"context"
	"time"
)

// cleanupCreateLimit is longer than any create on hardware that succeeded so far.
// A create that takes longer is stuck, and waiting for it only holds its server.
const cleanupCreateLimit = 3 * time.Hour

// cleanupCreateDeadline is when cleanup stops waiting for a create, so that it
// still has time to delete the cluster before its own deadline.
func cleanupCreateDeadline(deadline time.Time) time.Time {
	left := time.Until(deadline)
	return time.Now().Add(min(cleanupCreateLimit, left-min(30*time.Minute, left/2)))
}

// cleanupReader reads the cluster for its cleanup. On hardware the first read that
// finds it creating returns once the create settles, because the platform can keep
// the server of a cluster that's deleted before that.
func (p *pipelineRun) cleanupReader(uid string) func(context.Context) (*pipelineCluster, error) {
	if p.deleteWhileCreating || !pipelineOnHardware() {
		return p.readUntilDeadline
	}
	waited := false
	return func(ctx context.Context) (*pipelineCluster, error) {
		row, err := p.readUntilDeadline(ctx)
		deadline, bounded := ctx.Deadline()
		if err != nil || !isCreatingUID(row, uid) || waited || !bounded {
			return row, err
		}
		waited = true
		waiting, cancel := context.WithDeadline(ctx, cleanupCreateDeadline(deadline))
		defer cancel()
		row, err = p.waitCleanupCreate(waiting, row, p.deletePollInterval())
		if waiting.Err() != context.DeadlineExceeded || !isCreatingUID(row, uid) {
			return row, err
		}
		// Read again before writing in case the cluster changed at the deadline.
		row, err = p.readUntilDeadline(ctx)
		if err == nil && isCreatingUID(row, uid) {
			p.warnCleanupCreating(uid)
		}
		return row, err
	}
}

func isCreatingUID(row *pipelineCluster, uid string) bool {
	return row != nil && row.UID == uid && row.State == "creating"
}

// refusedReadLimit is how many reads in a row may fail before the wait gives up.
// The platform refuses a single read now and then.
const refusedReadLimit = 5

// waitCleanupCreate keeps the last creating row when it gives up.
func (p *pipelineRun) waitCleanupCreate(ctx context.Context, row *pipelineCluster, pause time.Duration) (*pipelineCluster, error) {
	uid, refused := row.UID, 0
	for isCreatingUID(row, uid) {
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

func (p *pipelineRun) warnCleanupCreating(uid string) {
	p.t.Helper()
	p.t.Logf("cleanup warning: %s was deleted while still creating, so the pool may not get its server back", describeCluster(p.path, uid))
}
