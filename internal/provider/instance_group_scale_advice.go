package provider

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func scaleAdvice(err error, blocked string) string {
	var e *k0rdent.APIError
	errors.As(err, &e)
	switch {
	case isWriteInFlight(err):
		return "The timeout ran out while a scale request was on its way, so the platform may have " +
			"admitted it. Apply again: the provider waits for a scale that's still running, then sends only what's missing."
	case e == nil:
		return ""
	case e.StatusCode == http.StatusServiceUnavailable:
		return "The platform kept answering 503 to the scale, and its message above says why. Some of " +
			"these clear on their own and some need an operator. Nothing was scaled. Apply again later, " +
			"and quote the request id if it persists."
	case isRefusedUntilTimeout(err):
		return "The platform was still refusing the scale when the `update` timeout ran out: another " +
			"operation on the group was in flight, or its quota accounting had not settled. Nothing was " +
			"scaled. Apply again, or raise the timeout."
	case blocked != "":
		return fmt.Sprintf("The instance group is %s, and the platform scales only an active group, "+
			"so waiting would not help.", blocked)
	case e.HasReason("QUOTA_EXCEEDED"):
		return quotaAdvice(quotaRefusals(e))
	case e.HasReason("POOL_COUNT_MISMATCH"):
		return "The number of hosts in a pool changed after the provider read it, so the platform didn't scale it. " +
			"The message above names the number it holds. Apply again: the provider sets the desired size to that number, " +
			"which provisions nothing, then grows from there."
	case e.HasReason("POOL_EMPTY"):
		return "The platform cannot grow an empty pool when it has no initialized reservation to extend. " +
			"This pool holds no hosts. Replacing the group with " +
			shellCommands("terraform apply -replace='<address>'") + " provisions it at the configured size, along with every other pool."
	case e.HasReason("POOL_HOSTS_NOT_PROVISIONED"):
		return "A host in the pool has not finished provisioning, and the platform scales a pool only " +
			"once every host it holds has. Apply again when it finishes. A host that cannot recover has to " +
			"be removed from the pool's reservation first."
	case e.HasReason("RESERVATION_RELEASED") && strings.Contains(e.Message, "counts reset to 0. Scale the pool up"):
		return "The platform cleared the pool, so it can grow again. Apply again."
	case e.HasReason("RESERVATION_RELEASED"):
		return "This instance group counts against organization limits, so the released pool cannot grow. " +
			"Run " + shellCommands("terraform apply -replace='<address>'") + " with the instance group's resource address to provision a new group."
	case e.HasReason("RESERVATION_DRIFTED"):
		return "The compute and infrastructure services disagree about this pool's reservation, and " +
			"nothing was changed. This clears once they agree again. If it does not, an administrator has " +
			"to reconcile them, and the request id is what to quote."
	}
	return ""
}

func quotaAdvice(refusals []quotaRefusal) string {
	if len(refusals) == 0 {
		return "The scale does not fit the quota. Grow the pools by less, free capacity, or have the limit raised. " +
			quotaReturnsLate
	}
	tightest := refusals[0]
	for _, q := range refusals[1:] {
		if q.Admissible < tightest.Admissible {
			tightest = q
		}
	}
	room := "free capacity in the organization or the project, or have the binding limit raised."
	if tightest.BindingScope != "" {
		room = "free capacity under the " + tightest.BindingScope + " limit, or have it raised."
	}
	const increases = "Requested and admissible are increases summed across the pools this apply grows, " +
		"not target sizes. "
	if tightest.Admissible <= 0 {
		return increases + "No increase fits: " + room + " " + quotaReturnsLate
	}
	hosts := "hosts"
	if tightest.Admissible == 1 {
		hosts = "host"
	}
	return increases + fmt.Sprintf("Grow them by at most %d %s in total, or %s", tightest.Admissible, hosts, room) +
		" " + quotaReturnsLate
}
