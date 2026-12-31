package provider

import (
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type legacyRow struct {
	suffix string
	values map[string]tftypes.Value
}

func (r legacyRow) text(name string) string {
	var s string
	if v, ok := r.values[name]; ok && v.IsKnown() && !v.IsNull() && v.As(&s) == nil {
		return s
	}
	return ""
}

func (r legacyRow) typeName() string { return ResourceName(r.suffix) }

func (r legacyRow) objectID() string {
	if r.suffix == vpcSecurityGroupsResourceSuffix {
		return r.text("vpc")
	}
	return r.text("id")
}

// contradiction returns the first mismatch between the live object and the
// row, or nil if it finds none.
func (r legacyRow) contradiction(live legacyRow, seen *legacyAnswer) error {
	if live.text("uid") == "" {
		return errors.New("the platform returned no UID")
	}
	// A binding has no lifecycle or tags of its own.
	if r.suffix != vpcSecurityGroupsResourceSuffix {
		if err := r.wireContradiction(seen.last); err != nil {
			return err
		}
	}
	fixed := legacyFixed[r.suffix]
	for _, name := range slices.Sorted(maps.Keys(fixed)) {
		if !fixed[name](r.values[name], live.values[name]) {
			return fmt.Errorf("its `%s` differs from the one in state, and that can't change in place", name)
		}
	}
	if r.suffix == securityGroupResourceSuffix && len(r.differing(live, []string{nameIngress, nameEgress})) > 0 {
		return errLegacySecurityGroupRules
	}
	return nil
}

var errLegacySecurityGroupRules = errors.New("its ingress or egress rules differ from the rules in state")

// legacySettings are the settings that an update can change, and that no
// platform answer fills in by itself.
var legacySettings = []string{nameDescription, nameDisplayName, "egress", "ingress", "tags"}

// differing keeps the names whose value isn't the same in both rows. Such a
// setting is a hint and no contradiction, because the stopped change may have
// set it.
func (r legacyRow) differing(other legacyRow, names []string) []string {
	var differ []string
	for _, name := range names {
		mine, known := r.values[name]
		theirs := other.values[name]
		if known && theirs.IsFullyKnown() && !mine.Equal(theirs) {
			differ = append(differ, name)
		}
	}
	return differ
}

func (r legacyRow) wireContradiction(w *wireOwner) error {
	if w == nil || w.ID != r.text("id") {
		return errors.New("the platform didn't confirm its ID")
	}
	if token := createTokenOfFreeform(&w.Tags); token != "" && !legacyToken.MatchString(token) {
		return errors.New("its create token isn't one that v0.1.0 writes. Another deployment made it, or this one did before a rollback to v0.1.0")
	}
	if was := r.text(nameState); w.State == creatingState && (was == settledState || was == updatingState) {
		return fmt.Errorf("it's still being created, while state recorded it as `%s`", was)
	}
	return nil
}

type fixedMatch func(prior, live tftypes.Value) bool

// legacyFixed lists, per kind, what the row records that can't change in place.
// TestLegacyFixedCoversReplacements checks it against the schemas.
var legacyFixed = map[string]map[string]fixedMatch{
	clusterResourceSuffix: {
		nameClusterTypeResolved: sameClusterTypeName, "vpc": sameRecorded,
		nameStorageCeiling: notLowered, nameSSHAccess: sameUsernames,
	},
	instanceGroupResourceSuffix: {
		nameClusterTypeResolved: sameClusterTypeVersion, "vpc": sameRecorded,
		nameNodePool: sameKeys, nameSSHAccess: sameUsernames,
	},
	networkResourceSuffix: {
		"type": sameRecorded, nameEVPNFabric: sameRecorded, nameInfiniBandFabric: sameRecorded, nameNVLinkFabric: sameRecorded,
		"vpc": sameRecorded, nameClusterID: sameValue,
	},
	securityGroupResourceSuffix: {"owner_kind": sameValue},
	subnetResourceSuffix: {
		nameNetwork: sameRecorded, nameAddressPool: sameRecorded, namePrefixLength: sameRecorded,
		subnetGatewayInput: sameRecorded, nameExcludeRanges: sameRecorded, "cidr": sameRecorded,
		nameGateway: sameRecorded, nameIPVersion: sameRecorded, nameClusterID: sameValue,
		nameDisplayName: sameValue, nameDescription: sameValue,
	},
	vpcPeeringResourceSuffix: {
		"vpc": sameRecorded, nameRemoteVPC: sameRecorded, nameLocalVPC: sameRecorded,
		nameDisplayName: sameValue, nameDescription: sameValue, tagsAllAttribute: sameValue,
	},
	fileStoreResourceSuffix:         {nameShareType: sameRecorded, nameExportLocations: sharesExport},
	projectResourceSuffix:           {nameOrganizationID: sameRecorded, nameRegion: sameRecorded},
	vpcSecurityGroupsResourceSuffix: {},
}

const (
	nameClusterTypeResolved = "cluster_type_resolved"
	nameExportLocations     = "export_locations"
)

func sameValue(prior, live tftypes.Value) bool { return prior.Equal(live) }

// sameRecorded compares the values in state, including nested attributes. A
// null means v0.1.0 recorded no value.
func sameRecorded(prior, live tftypes.Value) bool {
	if prior.IsNull() || prior.Equal(live) {
		return true
	}
	var before, now map[string]tftypes.Value
	if !prior.Type().Is(tftypes.Object{}) || live.IsNull() || prior.As(&before) != nil || live.As(&now) != nil {
		return false
	}
	for name, v := range before {
		if !sameRecorded(v, now[name]) {
			return false
		}
	}
	return true
}

func sameClusterTypeName(prior, live tftypes.Value) bool {
	was, ok := textOf(prior)
	now, _ := textOf(live)
	return !ok || sameClusterType(was, now)
}

func sameClusterTypeVersion(prior, live tftypes.Value) bool {
	was, ok := textOf(prior)
	now, _ := textOf(live)
	return !ok || was == now || clusterTypeRefEquivalent(was, now) != refMismatch
}

func textOf(v tftypes.Value) (string, bool) {
	var s string
	if v.IsNull() || !v.IsKnown() || v.As(&s) != nil {
		return "", false
	}
	return s, true
}

func notLowered(prior, live tftypes.Value) bool {
	was, ok := numberOf(prior)
	if !ok {
		return true
	}
	now, ok := numberOf(live)
	return ok && now.Cmp(was) >= 0
}

func numberOf(v tftypes.Value) (*big.Float, bool) {
	var n big.Float
	if v.IsNull() || !v.IsKnown() || v.As(&n) != nil {
		return nil, false
	}
	return &n, true
}

func sameKeys(prior, live tftypes.Value) bool {
	var was, now map[string]tftypes.Value
	if prior.IsNull() {
		return true
	}
	if live.IsNull() || prior.As(&was) != nil || live.As(&now) != nil {
		return false
	}
	return slices.Equal(slices.Sorted(maps.Keys(was)), slices.Sorted(maps.Keys(now)))
}

// sameUsernames leaves the keys out, since a response can spell a key another way.
func sameUsernames(prior, live tftypes.Value) bool {
	return prior.IsNull() || slices.Equal(eachText(prior, "username"), eachText(live, "username"))
}

// sharesExport accepts one common export because the backend can add or remove
// others. It also accepts an empty list on either side. A store may have no
// exports during creation, after a failure, or in a region
// that publishes none.
func sharesExport(prior, live tftypes.Value) bool {
	was, now := eachText(prior, "server", "path"), eachText(live, "server", "path")
	return len(was) == 0 || len(now) == 0 || slices.ContainsFunc(was, func(export string) bool { return slices.Contains(now, export) })
}

// eachText joins the named attributes of every object in a list or set, sorted.
func eachText(list tftypes.Value, names ...string) []string {
	var items []tftypes.Value
	if list.IsNull() || !list.IsKnown() || list.As(&items) != nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		var object map[string]tftypes.Value
		if item.As(&object) != nil {
			continue
		}
		texts := make([]string, 0, len(names))
		for _, name := range names {
			text, _ := textOf(object[name])
			texts = append(texts, text)
		}
		out = append(out, strings.Join(texts, "\n"))
	}
	slices.Sort(out)
	return out
}
