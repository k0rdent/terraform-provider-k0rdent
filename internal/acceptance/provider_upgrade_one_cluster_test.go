package acceptance

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

func awaitActiveCluster(ctx context.Context, read func(context.Context) (*pipelineCluster, error), uid string, limit, pause time.Duration) (*pipelineCluster, error) {
	waiting, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	last := ""
	for {
		row, err := read(waiting)
		if err == nil {
			var settled bool
			switch settled, err = settledActive(row, uid); {
			case err != nil:
				return nil, err
			case settled:
				return row, nil
			}
			last = row.State
			err = waitCleanupPoll(waiting, pause)
		}
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case waiting.Err() == nil:
			return nil, fmt.Errorf("reading the cluster: %w", err)
		case last == "":
			return nil, fmt.Errorf("blocked: no read of the cluster succeeded in %s: %w", limit, err)
		default:
			return nil, fmt.Errorf("blocked: the cluster is still %s after %s. An earlier check left it unfinished, and this destroy needs an active one", last, limit)
		}
	}
}

// settledActive is whether row is the cluster with uid and active. The error says
// why it can't become that.
func settledActive(row *pipelineCluster, uid string) (bool, error) {
	switch {
	case row == nil:
		return false, fmt.Errorf("the cluster is absent, want UID %q", uid)
	case row.UID != uid:
		return false, fmt.Errorf("cluster UID is %q, want %q", row.UID, uid)
	case slices.Contains([]string{"failed", "deleting", "deleted"}, row.State):
		return false, fmt.Errorf("blocked: the cluster can't become active from %q", row.State)
	}
	return row.State == "active", nil
}

func requireNoReplayWrites(t *testing.T, recorder *pipelineRecorder, step string) {
	t.Helper()
	var writes []pipelineRequest
	for _, row := range recorder.snapshot() {
		if pipelineWrite(row.method, row.path) {
			writes = append(writes, row)
		}
	}
	if len(writes) != 0 {
		t.Fatalf("%s sent writes: %v", step, writes)
	}
}
