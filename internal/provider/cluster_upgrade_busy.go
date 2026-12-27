package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type upgradeBusy struct {
	waits         int
	resentSettled bool
	target        string
	stepContext   context.Context
}

func (b *upgradeBusy) forStep(ctx context.Context, target string) context.Context {
	if b.stepContext == nil || b.target != target {
		b.target = target
		b.stepContext = k0rdent.WithRequestOperation(ctx, "upgradeCluster")
	}
	return b.stepContext
}

func (r *clusterResource) afterRefusedUpgrade(ctx context.Context, h heldCluster, up k0rdent.HTTPResulter, busy *upgradeBusy) (again bool, state k0rdent.ClusterState, err error) {
	resp, raw := up.HTTPResult()
	if statusOf(resp) != http.StatusConflict {
		return false, "", nil
	}
	var refusal *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(resp, raw), &refusal) && refusal.Reason == "PROJECT_REGION_MISMATCH" {
		return false, "", nil
	}
	read := h.nowReader(func(_ context.Context, a clusterAnswer) (clusterNow, error) {
		if !a.accepted() {
			return clusterNow{}, nil
		}
		return a.snapshot(), nil
	})
	now, readErr := read(ctx)
	if readErr != nil {
		tflog.Debug(ctx, "could not read the cluster after a refused upgrade step, so the refusal stands",
			map[string]any{nameCluster: h.id, nameError: redactDiagnosticText(readErr.Error())})
		return false, "", nil //nolint:nilerr // the refusal is what's reported, as busyDependency does
	}
	if !now.found {
		return false, "", nil
	}
	active := now.state == k0rdent.ClusterStateActive
	if !active && !cancellable(now.state) {
		return false, "", nil
	}
	if active && busy.resentSettled {
		return false, "", nil
	}
	if pauseErr := busy.pauseBeforeRetry(ctx, r.meta.Wait, active); pauseErr != nil {
		return false, now.state, pauseErr
	}
	if active {
		busy.resentSettled = true
		tflog.Info(ctx, "the platform refused the upgrade step, and the cluster already reads active, "+
			"so it's sent once more", withRequestID(map[string]any{nameCluster: h.id}, resp, raw))
		return true, "", nil
	}
	busy.waits++
	tflog.Info(ctx, "the platform refused the upgrade step while the cluster runs another operation, "+
		"so it's planned again once that finishes", withRequestID(map[string]any{
		nameCluster: h.id, nameState: string(now.state), nameExecution: now.execution, "waits": busy.waits,
	}, resp, raw))
	after, err := waitForClusterOperation(ctx, r.meta.Wait, "the cluster's other operation to finish", read, nil)
	if err != nil {
		return false, now.state, err
	}
	return after.found, "", nil
}

func (b upgradeBusy) pauseBeforeRetry(ctx context.Context, cfg waitConfig, settled bool) error {
	attempt := b.waits - 1
	if settled {
		attempt = 0
	}
	if attempt < 0 {
		return nil
	}
	return sleepOrCancel(ctx, fullJitter(backoffCeiling(cfg, attempt, time.Minute)))
}
