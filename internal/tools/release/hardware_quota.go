package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// errQuotaCap means the platform wouldn't refuse a server above the run's cap.
var errQuotaCap = errors.New("the platform doesn't keep this project at the run's servers")

// errNoUsage is a quota answer that leaves out its usage. It says nothing about any
// server.
var errNoUsage = errors.New("the project's quota doesn't say how many nodes it counts")

// settingsError is a setting that makes a reading impossible, however often it's
// tried.
type settingsError struct{ error }

func (e settingsError) Unwrap() error { return e.error }

// cappedQuota rejects a project whose effective node quota exceeds ceiling.
// Either the project or the organization can impose the limit. If both do, the
// lower limit applies.
//
// The platform enforces quota on each create. Another client can create a
// server after the runner reads usage. The runner can miss the response to a
// successful create or lose its count on interruption. The runner uses its
// count to schedule cases. It can't guarantee that a create will succeed.
func cappedQuota(ctx context.Context, api *k0rdent.ClientWithResponses, org, project string, ceiling int64) (realapi.NodeQuota, error) {
	quota, err := realapi.ProjectNodeQuota(ctx, api, org, project)
	switch {
	case err != nil:
		return quota, err
	case quota.Limit == nil:
		return quota, fmt.Errorf("%w: neither project %s nor its organization has an enforced node quota. Set one of at most %s=%d", errQuotaCap, project, hardwareNodeBudget, ceiling)
	case *quota.Limit > ceiling:
		return quota, fmt.Errorf("%w: the lowest node quota of project %s and its organization is %d, above %s=%d", errQuotaCap, project, *quota.Limit, hardwareNodeBudget, ceiling)
	}
	return quota, nil
}

// errQuotaRefused is a case whose log has the platform's refusal of a server.
var errQuotaRefused = errors.New("the project's quota refused a server")

func quotaRefusalIn(log io.ReadSeeker) error {
	if _, err := log.Seek(0, io.SeekStart); err != nil {
		return err
	}
	lines := bufio.NewScanner(log)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		if strings.Contains(lines.Text(), "QUOTA_EXCEEDED") {
			return errQuotaRefused
		}
	}
	return lines.Err()
}

// crowdedOut checks for a quota refusal before the case acquired a cluster.
// Servers outside the run must have counted against quota during the case. This
// is evidence of possible contention between the usage check and the create.
func (p *hardwarePool) crowdedOut(ctx context.Context, ended *activeCase, err error) bool {
	if !errors.Is(err, errQuotaRefused) || errors.Is(err, errHardwareLeftover) || p.stopped != nil || ctx.Err() != nil {
		return false
	}
	made, unread := ended.clusters()
	p.readUsage(ctx)
	return !p.ledger.foreignAt.Before(ended.started) && unread == nil && len(made) == 0
}

// waitAgain puts a crowded out case back in the queue, for as long as a case
// waits for anybody's servers.
func (p *hardwarePool) waitAgain(c pooledCase, err error) error {
	if c.refused.IsZero() {
		c.refused = time.Now()
	}
	if time.Since(c.refused) >= serverWait {
		return fmt.Errorf("%w: %w", p.neverFree(c.name), err)
	}
	p.waiting = append(p.waiting, c)
	slices.SortFunc(p.waiting, p.before)
	fmt.Fprintf(p.report, "The project's quota refused the cluster of %s, because somebody else's server took its room. The case waits for that and starts again.\n", c.name)
	return nil
}

// requireQuotaCap checks that the platform bounds the servers the run can use.
func (d *hardwareReleaseDriver) requireQuotaCap(ctx context.Context) error {
	if err := requireServerCap(d.do[hardwareNodeBudget]); err != nil {
		return err
	}
	if d.do[poolcapacity.SourceSetting] != "" {
		_, err := d.readReservedCapacity(ctx)
		if errors.Is(err, errHardwareCapacityInsufficient) {
			return nil // the preflight checks how much capacity is available
		}
		return err
	}
	_, err := d.readQuota(ctx)
	return err
}

// showQuota reads what a hardware run would check first and prints it. It creates
// nothing and writes no file, so it can run long before the real start.
func showQuota(ctx context.Context, e env, out io.Writer) error {
	d := &hardwareReleaseDriver{do: e}
	if e[poolcapacity.SourceSetting] != "" {
		c, err := d.readReservedCapacity(ctx)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "The organization has %d reserved Machines, %d free. Nothing was created.\n", c.Budget, c.Pools[0].Free)
		return err
	}
	if err := d.requireQuotaCap(ctx); err != nil {
		return err
	}
	quota, err := d.readQuota(ctx)
	if err != nil {
		return err
	}
	u, err := d.usage(ctx)
	if err != nil {
		return err
	}
	if quota.Used == nil {
		return errNoUsage
	}
	_, err = fmt.Fprintf(out, "The platform holds project %s at no more than %d servers, and %s is %s. The quota that binds is the %s's: it counts %d of %d. The project lists %d clusters. Nothing was created.\n",
		e["K0RDENT_PROJECT"], *quota.Limit, hardwareNodeBudget, e[hardwareNodeBudget], quota.Where(), *quota.Scope.Used, *quota.Scope.Limit, len(u.clusters))
	return err
}

func (d *hardwareReleaseDriver) readQuota(ctx context.Context) (realapi.NodeQuota, error) {
	org, project, err := hardwareQuotaScope(d.do)
	if err != nil {
		return realapi.NodeQuota{}, settingsError{err}
	}
	ceiling, err := hardwareBudgetCap(d.do[hardwareNodeBudget])
	if err != nil {
		return realapi.NodeQuota{}, settingsError{err}
	}
	api, err := d.client()
	if err != nil {
		return realapi.NodeQuota{}, settingsError{errors.New("hardware quota requires a valid K0RDENT_ENDPOINT")}
	}
	return cappedQuota(ctx, api, org, project, ceiling)
}
