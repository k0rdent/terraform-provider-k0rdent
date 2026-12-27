package provider

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// adoptions is what the two halves of a replacement with `adopt_only` tell each
// other. Terraform deletes a tainted row before or after it creates the new
// one, in one provider process, and gives neither half the other's row.
type adoptions struct {
	mu sync.Mutex
	// released are the rows that a delete let go, by import ID.
	released map[string]releasedRow
	// unproven has the UIDs of the clusters that a create found and couldn't
	// show to be this configuration's.
	unproven map[string]bool
	// lookedFor has the import IDs of the creates that no delete had let a row
	// go for. Each can be new, or have its old row deleted afterwards. It's true
	// for one that recorded a cluster.
	lookedFor map[string]bool
	// walk names the plan or the apply that this provider serves.
	walk string
}

func (a *adoptions) thisWalk() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.walk == "" {
		a.walk = uuid.NewString()
	}
	return a.walk
}

func (a *adoptions) lookFor(importID string, recorded bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lookedFor == nil {
		a.lookedFor = map[string]bool{}
	}
	a.lookedFor[importID] = recorded
}

// strands reports whether a delete can be the second half of a replacement
// whose create looked for another cluster, and whether one recorded its own.
// planned is the walk that planned it.
func (a *adoptions) strands(planned, importID string) (stranded, recorded bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, same := a.lookedFor[importID]
	stranded = planned != "" && planned == a.walk && len(a.lookedFor) != 0 && !same
	return stranded, stranded && slices.Contains(slices.Collect(maps.Values(a.lookedFor)), true)
}

type releasedRow struct {
	uid string
	raw tftypes.Value
}

func (a *adoptions) release(importID string, row releasedRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released == nil {
		a.released = map[string]releasedRow{}
	}
	a.released[importID] = row
}

// takeBack hands a released row to the create that follows its delete.
func (a *adoptions) takeBack(importID string) (releasedRow, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	row, found := a.released[importID]
	delete(a.released, importID)
	return row, found
}

func (a *adoptions) leaveUnproven(uid string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.unproven == nil {
		a.unproven = map[string]bool{}
	}
	a.unproven[uid] = true
}

func (a *adoptions) leftUnproven(uid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.unproven[uid]
}

func isAdoptOnly(ctx context.Context, config tfsdk.Config) bool {
	if config.Schema == nil || config.Raw.IsNull() {
		return false
	}
	var value types.Bool
	return !config.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &value).HasError() && value.ValueBool()
}
