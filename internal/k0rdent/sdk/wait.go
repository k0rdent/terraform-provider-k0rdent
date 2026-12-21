package sdk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

// WaitForProjectDeletion waits for the organization to stop serving a project
// after it has accepted a delete. A project that returns to a steady status
// causes the wait to fail.
func (c *Client) WaitForProjectDeletion(ctx context.Context, orgID, id string, interval time.Duration) error {
	opts := behavior.WaitOptions{
		Interval: interval,
		Deleting: true,
		Failure: []string{
			string(k0rdent.ProjectStatusActive),
			string(k0rdent.ProjectStatusSuspended),
			string(k0rdent.ProjectStatusDisabled),
		},
	}
	_, err := behavior.Wait(ctx, id, opts, func(ctx context.Context) (k0rdent.Project, string, error) {
		project, err := c.GetProjectInOrg(ctx, orgID, id)
		return project, stateValue(project.Status), err
	})
	return err
}

func (c *Client) waitForCluster(ctx context.Context, region, project, id string, interval time.Duration, deleting bool) (Cluster, error) {
	if !deleting {
		return (cluster.Client{Wire: c.wire, Policy: c.policy}).WaitForCluster(ctx, region, project, id, interval)
	}
	return waitForResource(ctx, id, behavior.WaitOptions{Interval: interval, Deleting: true}, "", func(ctx context.Context) (Cluster, string, error) {
		result, err := c.GetCluster(ctx, region, project, id, nil)
		return result, string(cluster.LifecycleState(result)), err
	})
}

func (c *Client) waitForNetwork(ctx context.Context, region, project, id string, interval time.Duration, deleting bool) (Network, error) {
	read := func(ctx context.Context) (Network, string, error) {
		result, err := c.GetNetwork(ctx, region, project, id)
		return result, result.State, err
	}
	if !deleting {
		return waitForResource(ctx, id, behavior.WaitOptions{Interval: interval}, "", read)
	}

	// A successful delete can still read back a pre-delete state.
	opts := behavior.WaitOptions{Interval: interval, Deleting: true}
	provisional := []string{"failed", "active", "creating", "updating"}
	var failure behavior.ProvisionalFailure
	return behavior.Wait(ctx, id, opts, func(ctx context.Context) (Network, string, error) {
		result, state, err := read(ctx)
		failing := slices.Contains(provisional, state)
		if err == nil && failure.Age(failing, time.Time{}) >= behavior.ProvisionalFailureWindow {
			err = fmt.Errorf("network remained %s after delete", state)
		}
		return result, state, err
	})
}

func waitForResource[T any](ctx context.Context, id string, opts behavior.WaitOptions, failedBeforeActive string,
	read func(context.Context) (T, string, error)) (T, error) {
	failures := []string{"failed"}
	if opts.Deleting {
		failures = append(failures, "active", "creating", "updating")
	} else if failedBeforeActive != "" {
		failures = append(failures, failedBeforeActive)
	}
	opts.Success, opts.Failure = []string{"active"}, failures
	return behavior.Wait(ctx, id, opts, read)
}

func stateValue[S ~string](state *S) string {
	if state == nil {
		return ""
	}
	return string(*state)
}

// WaitForFileStore polls until the store reports active with settled
// consumers. It returns the last store read, and an error when the store fails,
// a consumer fails to reconcile, or the context ends.
func (c *Client) WaitForFileStore(ctx context.Context, region, project, id string, interval time.Duration) (FileStore, error) {
	read := c.watchFileStore(region, project, id)
	return waitForResource(ctx, id, behavior.WaitOptions{Interval: interval}, "deleting", func(attempt context.Context) (FileStore, string, error) {
		store, err := read(attempt)
		if err != nil {
			return FileStore{}, "", err
		}
		state, err := fileStoreWaitState(store)
		return store, state, err
	})
}

func fileStoreWaitState(store FileStore) (string, error) {
	state := stateValue(store.State)
	if state != string(k0rdent.FileStoreStateActive) {
		return state, nil
	}
	if store.LastChangeFailed() {
		return state, errors.New("the active file store's latest change failed")
	}
	if !store.ConsumersSettled() {
		return "reconciling", nil
	}
	if store.Reconciling != nil && *store.Reconciling {
		return state, errors.New("a file store consumer failed to reconcile")
	}
	return state, nil
}

// WaitForFileStoreDeletion polls until the store is gone. A store that fails
// during teardown or returns to a steady state ends the wait with an error.
func (c *Client) WaitForFileStoreDeletion(ctx context.Context, region, project, id string, interval time.Duration) error {
	read := c.watchFileStore(region, project, id)
	_, err := waitForResource(ctx, id, behavior.WaitOptions{Interval: interval, Deleting: true}, "", func(attempt context.Context) (FileStore, string, error) {
		store, err := read(attempt)
		state := stateValue(store.State)
		if err == nil && state == string(k0rdent.FileStoreStateDeleting) && store.LastChangeFailed() {
			return store, state, errors.New("file store teardown failed")
		}
		return store, state, err
	})
	return err
}

// WaitForFileStoreConsumer polls until one consumer of the store reports
// active. A failed or deleting grant ends the wait and returns its status.
// A grant that disappears after being observed ends the wait immediately.
// An empty reference is rejected before any request is sent.
func (c *Client) WaitForFileStoreConsumer(ctx context.Context, region, project, id, ref string, interval time.Duration) (FileStoreConsumerStatus, error) {
	if ref == "" {
		return FileStoreConsumerStatus{}, errors.New("consumer reference is required")
	}
	opts := behavior.WaitOptions{
		Interval: interval,
		Success:  []string{string(k0rdent.FileStoreConsumerStatusStateActive)},
		Failure: []string{
			string(k0rdent.FileStoreConsumerStatusStateFailed),
			string(k0rdent.FileStoreConsumerStatusStateDeleting),
		},
	}
	var last FileStoreConsumerStatus
	read := c.watchFileStore(region, project, id)
	_, err := behavior.Wait(ctx, id+"/"+ref, opts, func(attempt context.Context) (FileStoreConsumerStatus, string, error) {
		store, err := read(attempt)
		if err != nil {
			return FileStoreConsumerStatus{}, "", err
		}
		seen := last.Ref != nil
		last = FileStoreConsumerStatus{}
		for _, status := range slices.Backward(store.ConsumerStatus) {
			if status.Ref != nil && *status.Ref == ref {
				last = status
				break
			}
		}
		state := stateValue(store.State)
		if state == string(k0rdent.FileStoreStateFailed) || state == string(k0rdent.FileStoreStateDeleting) {
			return last, "", fmt.Errorf("file store entered %q", state)
		}
		if seen && last.Ref == nil {
			return last, "", errors.New("consumer disappeared from the file store")
		}
		return last, stateValue(last.State), nil
	})
	return last, err
}

func (c *Client) watchFileStore(region, project, id string) func(context.Context) (FileStore, error) {
	client := filestore.Client{Wire: c.wire, Policy: c.policy}
	watch := client.WatchFileStore(region, project, id, "")
	return func(ctx context.Context) (FileStore, error) {
		store, _, err := watch.Read(ctx)
		if err != nil {
			return FileStore{}, err
		}
		return *store, nil
	}
}
