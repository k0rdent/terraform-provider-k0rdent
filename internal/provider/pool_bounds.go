package provider

import (
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

type poolBounds struct {
	versionBounds
	typeID string
	pin    string
}

func (c poolCatalog) bounds() (poolBounds, bool) {
	if c.snapshot.Version == nil {
		return poolBounds{}, false
	}
	return poolBounds{newVersionBounds(*c.snapshot.Version, c.snapshot.NodePools), c.typeID, c.pin}, true
}

func (b poolBounds) versionDescription() string {
	desc := fmt.Sprintf("ClusterType %q version %d", b.typeID, b.number)
	if b.pin != "" {
		return desc + fmt.Sprintf(" (%s)", b.pin)
	}
	return desc + " (the current version used for this plan)"
}

func (b poolBounds) guidance() string {
	source := clusterTypeDataSourceSuffix
	if b.pin != "" {
		source = clusterTypeVersionDataSourceSuffix
	}
	detail := fmt.Sprintf(" See `node_pools` in the `%s` data source.", ResourceName(source))
	if b.pin == "" {
		detail += " An unpinned create can use a newer version at apply."
	}
	return detail
}

const poolBoundsDestroyGuidance = " To destroy this object, first undo the `node_pool` edit, or run `terraform destroy -refresh=false`."
const replacementPoolBoundsDestroyGuidance = " To destroy this object, first undo the change that forces the replacement, or run `terraform destroy -refresh=false`."

func (b poolBounds) check(counts map[string]int64, countAttr, recovery string, diags *diag.Diagnostics) {
	// Nil means the catalog did not report pools. An empty map confirms
	// the type has no pools, so every configured pool is absent.
	if b.pools == nil {
		return
	}
	guidance := b.guidance() + recovery
	for _, id := range sortedKeys(counts) {
		count := counts[id]
		key := path.Root(nameNodePool).AtMapKey(id)
		pool, exists := b.pools[id]
		switch {
		case !exists:
			detail := fmt.Sprintf("%s has no pool %q.", b.versionDescription(), id)
			if len(b.pools) != 0 {
				detail += fmt.Sprintf(" It lists these pools: %s. Use a listed pool ID in `node_pool`.", quoteEach(sortedKeys(b.pools)))
			}
			diags.AddAttributeError(key, "Node pool is absent from the ClusterType", detail+guidance)
		case !poolCountFits(pool, count):
			detail := fmt.Sprintf("%s allows %s nodes in pool %q. The configured count is %d.",
				b.versionDescription(), poolCountRange(pool), id, count)
			diags.AddAttributeError(key.AtName(countAttr), "Node pool count is outside the ClusterType bounds", detail+guidance)
		}
	}
}

func (c poolCatalog) checkCreate(counts map[string]int64, countAttr, recovery string, diags *diag.Diagnostics) {
	b, known := c.bounds()
	if !known {
		return
	}
	b.check(counts, countAttr, recovery, diags)
	for _, pool := range c.snapshot.NodePools {
		if _, configured := counts[pool.Id]; configured || pool.NodeCountDefault != nil {
			continue
		}
		detail := fmt.Sprintf("%s allows %s nodes in pool %q. It has no default count. Set `%s` for this pool in `node_pool`.",
			b.versionDescription(), poolCountRange(b.pools[pool.Id]), pool.Id, countAttr)
		diags.AddAttributeError(path.Root(nameNodePool).AtMapKey(pool.Id), "Node pool requires an explicit count", detail+b.guidance()+recovery)
	}
}
