package realapi

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/hardwareturn"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// createWaitVariable shortens the wait for tests.
const createWaitVariable = "REAL_API_CREATE_WAIT"

const createPause = 5 * time.Second

// NothingDestroyed is in what a run says when it leaves a cluster that's still
// being created.
const NothingDestroyed = "nothing was destroyed"

// createGuard keeps a destroy away from a cluster or a host group that the
// platform is still creating, or updating, which can add a server. Deleted then,
// it can take its servers with it. A leftover can be destroyed later, so what doesn't settle is left alone.
type createGuard struct {
	api             func() (*k0rdent.ClientWithResponses, error)
	region, project string
	ours            func(id string) bool
	unread          time.Duration // how long the lists may stay unreadable
	pause           time.Duration
	say             func(string, ...any)
	waited          time.Duration // time spent waiting for creation across destroy attempts
}

// settled returns nil once nothing of this run is being created.
func (g *createGuard) settled(ctx context.Context) error {
	limit, err := seconds(createWaitVariable, int(hardwareturn.CreateLimit/time.Second))
	if err != nil {
		return err
	}
	remaining := max(0, limit-g.waited)
	var busy, blind time.Time
	defer func() {
		if !busy.IsZero() {
			g.waited += time.Since(busy)
		}
	}()
	for {
		creating, upgrading, err := g.creating(ctx)
		remaining = max(remaining, g.upgradeWait(upgrading))
		switch {
		case ctx.Err() != nil:
			return errStopped
		case err != nil:
			if blind.IsZero() {
				blind = time.Now()
			}
			if time.Since(blind) >= g.unread {
				return fail("%s, because the platform doesn't say whether a cluster is still being created: %v", NothingDestroyed, err)
			}
		case creating == "":
			return nil
		default:
			blind = time.Time{}
			first := busy.IsZero()
			if first {
				busy = time.Now()
			}
			if time.Since(busy) >= remaining {
				return fail("%s is still being created or updated after %s, so %s. Deleted now, it can take its servers with it. Run terraform destroy once it is active or failed",
					creating, took(g.waited+time.Since(busy)), NothingDestroyed)
			}
			if first {
				g.say("%s is still being created or updated. Its destroy waits up to %s for that", creating, took(remaining))
			}
		}
		pause := g.pause
		if !busy.IsZero() && err == nil {
			pause = min(pause, max(0, remaining-time.Since(busy)))
		}
		if sleep(ctx, pause) != nil {
			return errStopped
		}
	}
}

func (g *createGuard) upgradeWait(upgrading bool) time.Duration {
	if upgrading && os.Getenv(createWaitVariable) == "" {
		return HardwareUpgradeTimeout() - g.waited
	}
	return 0
}

// creating names what the platform is still creating for this run.
func (g *createGuard) creating(ctx context.Context) (string, bool, error) {
	api, err := g.api()
	if err != nil {
		return "", false, err
	}
	var names []string
	var upgrading bool
	for _, collection := range (projectInventory{c: api, region: g.region, project: g.project}).serverHolders() {
		rows, err := collection.inventoryList.rows(ctx)
		if err != nil {
			return "", false, err
		}
		for _, row := range rows {
			if g.ours(row.ID) && hardwareturn.CleanupBlocked(row.State) {
				names = append(names, collection.label+" "+row.ID)
				upgrading = upgrading || row.State == "updating" && row.TargetClusterTypeVersion != ""
			}
		}
	}
	return strings.Join(names, " and "), upgrading, nil
}
