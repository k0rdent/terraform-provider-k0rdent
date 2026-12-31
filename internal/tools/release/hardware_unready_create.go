package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os/exec"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

var errUnreadyCreate = errors.New("the cluster didn't become ready and its removal was confirmed")

const unreadyCreateReason = "The cluster didn't become ready. The platform confirmed its removal."

func (d *hardwareReleaseDriver) failedCommand(ctx context.Context, step releaseStep, log io.ReadSeeker, cause error) error {
	failure := errors.Join(previousReleaseFailure(ctx, step, log, cause), quotaRefusalIn(log))
	if step.Step == stepStorage {
		if left := d.storageVolumeFailure(ctx, log, cause, failure); left != nil {
			return errors.Join(failure, left)
		}
	}
	if ctx.Err() != nil || errors.Is(failure, errPreviousReleaseCreate) || errors.Is(failure, errQuotaRefused) ||
		errors.Is(failure, errHardwareLeftover) || !ordinaryHardwareExit(cause) {
		return failure
	}
	if _, err := log.Seek(0, io.SeekStart); err != nil || !hardwareturn.UnreadyCreateIn(log, step.Step == stepRest) {
		return failure
	}
	if d.confirmCreatedClustersGone(ctx) {
		return errors.Join(errUnreadyCreate, failure)
	}
	return failure
}

func ordinaryHardwareExit(cause error) bool {
	exit, ok := errors.AsType[*exec.ExitError](cause)
	return ok && exit.ExitCode() > 0 && exit.ExitCode() < 128
}

// confirmCreatedClustersGone checks the exact scopes recorded in the create
// responses. A cluster missing from a list, or a gateway 404, proves nothing.
func (d *hardwareReleaseDriver) confirmCreatedClustersGone(ctx context.Context) bool {
	dir := d.do[hardwareturn.DirEnv]
	if dir == "" {
		return false
	}
	made, err := (&hardwareturn.Desk{Dir: dir}).Made()
	if err != nil || len(made) == 0 {
		return false
	}
	list, err := realapi.ReadHardwareSweep(d.do[realapi.HardwareSweepNames], d.do[realapi.HardwareSweepRun], d.do["K0RDENT_ENDPOINT"])
	if err != nil || len(list.Damaged) > 0 {
		return false
	}
	api, err := d.client()
	if err != nil {
		return false
	}
	for _, uid := range made {
		if !recordedClusterGone(ctx, api, list, uid) {
			return false
		}
	}
	return true
}

func recordedClusterGone(ctx context.Context, api *k0rdent.ClientWithResponses, list realapi.HardwareSweepList, uid string) bool {
	found := false
	for o := range list.Made {
		if o.Kind != "cluster" || o.UID != uid {
			continue
		}
		found = true
		_, err := behavior.Call[k0rdent.Cluster](ctx, behavior.DefaultRetryPolicy(), http.MethodGet, "getCluster", func(ctx context.Context) (*http.Response, error) {
			return api.GetCluster(ctx, o.Region, o.Project, o.ID, nil)
		}, http.StatusOK)
		if !errors.Is(err, k0rdent.ErrNotFound) {
			return false
		}
	}
	return found
}
