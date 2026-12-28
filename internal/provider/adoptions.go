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

// adoptions tracks information shared between the create and delete phases of
// an `adopt_only` replacement. Terraform runs both in one provider process, in
// either order, without passing either phase the other row.
type adoptions struct {
	mu sync.Mutex
	// released indexes rows released during deletion by import ID.
	released map[string]releasedRow
	// unproven has the UIDs of the clusters that a create found and couldn't
	// show to be this configuration's.
	unproven map[string]bool
	// lookedFor maps import IDs to whether the create recorded a cluster. It
	// tracks creates with no previously released row, including new resources
	// and replacements that delete the old row afterwards.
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

// strands checks whether this delete could follow a replacement create that
// looked for a different cluster. If so, it also reports whether any such
// create recorded a cluster. planned identifies the walk
// that planned the delete.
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
