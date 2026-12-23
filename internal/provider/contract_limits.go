package provider

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const idMaxLength = 63

var (
	macAddressPattern = regexp.MustCompile(k0rdent.ConsumerNetworkMacAddressPattern)
	guidPattern       = regexp.MustCompile(k0rdent.ConsumerNetworkGuidPattern)
	mountPathPattern  = regexp.MustCompile(k0rdent.ConsumerMountPathPattern)
	vlanIDPattern     = regexp.MustCompile(k0rdent.NetworkCreateRequestEVPNVlanIdPattern)
	pkeyPattern       = regexp.MustCompile(k0rdent.NetworkCreateRequestInfiniBandInfinibandPkeyPattern)
	instanceIDPattern = regexp.MustCompile(k0rdent.GetInstancePathIdPattern)
	uuidPattern       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// The platform enforces the VLAN range separately from the contract's digit pattern.
var evpnVLANID = stringCheck{
	described: "Use \"auto\" or a VLAN number from 1 to 4094 with no leading zero.",
	check: func(raw string) (string, string) {
		if raw == "auto" {
			return "", ""
		}
		id, err := strconv.Atoi(raw)
		if err != nil || id < 1 || id > 4094 || !vlanIDPattern.MatchString(raw) {
			return "Invalid EVPN VLAN ID", "Set evpn.vlan_id to \"auto\" or a VLAN number from 1 to 4094 with no leading zero."
		}
		return "", ""
	},
}

func idValidators() []validator.String {
	return []validator.String{urlSafeIdentifier, stringvalidator.LengthAtMost(idMaxLength)}
}

var versionIDCheck = stringCheck{
	described: "must be a ClusterType version id, which is a UUID",
	check: func(raw string) (string, string) {
		if uuidPattern.MatchString(raw) {
			return "", ""
		}
		return "Not a version id", fmt.Sprintf("%q is not a UUID. Version ids come from `%s`.",
			raw, ResourceName(clusterTypeVersionsDataSourceSuffix))
	},
}

var clusterTypeVersionRef = stringCheck{
	described: "must be a ClusterType reference whose version, when it names one, is a UUID",
	check: func(ref string) (string, string) {
		if p, parseable := clusterTypeSentPath(ref); parseable {
			if _, ok := clusterTypeURIRegion(p); !ok {
				return "", ""
			}
		}
		// Read the original value so normalization cannot hide an invalid version.
		const typesSegment = "/cluster-types/"
		at := strings.LastIndex(ref, typesSegment)
		if at < 0 {
			return "", ""
		}
		_, after, _ := strings.Cut(ref[at+len(typesSegment):], "/")
		versionsWord := strings.Trim(versionsSegment, "/")
		if after != versionsWord && !strings.HasPrefix(after, versionsWord+"/") {
			return "", ""
		}
		version := strings.TrimPrefix(strings.TrimPrefix(after, versionsWord), "/")
		if uuidPattern.MatchString(version) {
			return "", ""
		}
		return "Not a ClusterType version",
			fmt.Sprintf("%q names the version %q, which isn't a UUID. A version is named by the "+
				"`version_id` the cluster type versions data source reports, as "+
				"`.../cluster-types/<id>/versions/<version_id>`.", ref, version)
	},
}

type describedList struct {
	validator.List
	text string
}

func (d describedList) Description(context.Context) string         { return d.text }
func (d describedList) MarkdownDescription(context.Context) string { return d.text }

type describedMap struct {
	validator.Map
	text string
}

func (d describedMap) Description(context.Context) string         { return d.text }
func (d describedMap) MarkdownDescription(context.Context) string { return d.text }

var idRule = fmt.Sprintf("must use lowercase letters, digits and hyphens. Start with a letter. "+
	"End with a letter or digit. Use at most %d characters", idMaxLength)

func poolKeys() validator.Map {
	return describedMap{mapvalidator.KeysAre(idValidators()...), "each pool id " + idRule}
}

func idList(what string) validator.List {
	return describedList{listvalidator.ValueStringsAre(idValidators()...), "each " + what + " " + idRule}
}

// The platform parses the reference as submitted, including a trailing slash.
func clusterTypeSentPath(ref string) (string, bool) {
	u, err := url.Parse(ref)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	return u.Path, true
}

func clusterTypeURIRegion(path string) (region string, ok bool) {
	const middle = "/compute/cluster-types/"
	const versions = "/versions/"
	if hasControlCharacter(path) {
		return "", false
	}
	rest, ok := strings.CutPrefix(path, clusterTypeRefRegionsPrefix)
	if !ok || strings.ContainsAny(rest, "?#") {
		return "", false
	}
	region, tail, _ := strings.Cut(rest, middle)
	slug, version, pinned := strings.Cut(tail, versions)
	if pinned && (version == "" || strings.Contains(version, "/")) {
		return "", false
	}
	if region == "" || slug == "" || strings.Contains(region, "/") || strings.Contains(slug, "/") {
		return "", false
	}
	return region, true
}

const versionsSegment = "/versions/"
