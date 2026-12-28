package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

const capacityReadFloor = 5 * time.Second

type capacityBlocker struct {
	name, path, token string
	uid, last         string
	visible           bool
	window, pause     time.Duration
	now               func() time.Time
	sleep             func(time.Duration)
	api               capacityAPI
	logf              func(string, ...any)
}

type capacityOwnershipError struct{ reason string }

func (e *capacityOwnershipError) Error() string { return e.reason }

func (b *capacityBlocker) description() string {
	uid := b.uid
	if uid == "" {
		uid = "unknown"
	}
	return fmt.Sprintf("%s (UID %s, last state %s)", b.name, uid, b.last)
}

func (b *capacityBlocker) note(row *pipelineCluster) {
	if b.uid == "" {
		b.uid = row.UID
	}
	if row.State != "" {
		b.last = row.State
	}
}

func (b *capacityBlocker) read(ctx context.Context, deadline time.Time) (*pipelineCluster, error) {
	raw, err := b.api.request(ctx, deadline, http.MethodGet, b.path, nil, http.StatusOK, http.StatusNotFound)
	if err != nil || raw == nil {
		return nil, err
	}
	row, err := capacityClusterObject(raw)
	if err != nil {
		return nil, err
	}
	if row.Tags[createTokenKey] != b.token {
		return nil, &capacityOwnershipError{"create token no longer belongs to this run"}
	}
	if row.UID == "" || b.uid != "" && row.UID != b.uid {
		return nil, &capacityOwnershipError{fmt.Sprintf("unexpected or missing UID %q. No write was sent", row.UID)}
	}
	b.note(row)
	b.visible = true
	return row, nil
}

func capacityClusterObject(raw []byte) (*pipelineCluster, error) {
	var row *pipelineCluster
	if err := json.Unmarshal(raw, &row); err != nil || row == nil {
		return nil, errors.New("cluster response came without a JSON object")
	}
	return row, nil
}

func (b *capacityBlocker) create(ctx context.Context, payload any) error {
	raw, err := b.api.request(ctx, b.now().Add(harnessCallLimit), http.MethodPost, clusterCollection, payload,
		http.StatusOK, http.StatusCreated, http.StatusAccepted)
	if err != nil {
		return err
	}
	if len(raw) != 0 {
		row, err := capacityClusterObject(raw)
		if err != nil {
			return err
		}
		b.note(row)
	}
	deadline := b.now().Add(b.window)
	outage := readOutage{logf: b.logf, sleep: b.sleep}
	for b.now().Before(deadline) {
		row, err := b.read(ctx, deadline)
		if err != nil {
			if stop := outage.ride(ctx, "GET "+b.path, err); stop != nil {
				return fmt.Errorf("capacity blocker %s: %w", b.description(), stop)
			}
			continue
		}
		outage.misses = 0
		if row != nil && row.State == "failed" {
			return fmt.Errorf("capacity blocker failed to create: %s", b.description())
		}
		if row != nil && row.State == "active" {
			return nil
		}
		b.sleep(b.pause)
	}
	return fmt.Errorf("capacity blocker didn't become active: %s", b.description())
}

func (b *capacityBlocker) remove() error {
	ctx := context.Background()
	deadline := b.now().Add(b.window)
	var absentAt time.Time
	var lastErr error
	for b.now().Before(deadline) {
		var err error
		absentAt, err = b.removeOnce(ctx, deadline)
		var ownership *capacityOwnershipError
		switch {
		case errors.As(err, &ownership):
			return fmt.Errorf("capacity blocker %s: %w. Last error: %v", b.description(), err, lastErr)
		case err != nil:
			lastErr = err
		case !absentAt.IsZero() && b.visible:
			return nil
		}
		b.sleep(min(b.pause, max(0, deadline.Sub(b.now()))))
	}
	if !b.visible && !absentAt.IsZero() && deadline.Sub(absentAt) <= b.pause {
		return nil
	}
	return fmt.Errorf("capacity blocker didn't reach 404: %s. Last error: %v", b.description(), lastErr)
}

func (b *capacityBlocker) removeOnce(ctx context.Context, deadline time.Time) (time.Time, error) {
	now := b.now()
	readDeadline := now.Add(max(capacityReadFloor, deadline.Sub(now)))
	row, err := b.read(ctx, readDeadline)
	if err != nil {
		return time.Time{}, err
	}
	if row == nil {
		return b.now(), nil
	}
	return time.Time{}, b.reconcile(ctx, deadline, row)
}

func (b *capacityBlocker) reconcile(ctx context.Context, deadline time.Time, row *pipelineCluster) error {
	accepted := []int{http.StatusOK, http.StatusAccepted, http.StatusNoContent, http.StatusNotFound, http.StatusConflict}
	if row.Operation.Status == "cancelling" {
		return nil
	}
	if slices.Contains([]string{"creating", "updating"}, b.last) && row.Operation.ExecutionID != "" {
		_, err := b.api.request(ctx, deadline, http.MethodPost, b.path+"/cancel", map[string]string{"executionId": row.Operation.ExecutionID}, accepted...)
		return err
	}
	if b.last == "deleting" || b.last == "deleted" {
		return nil
	}
	_, err := b.api.request(ctx, deadline, http.MethodDelete, b.path, nil, accepted...)
	return err
}
