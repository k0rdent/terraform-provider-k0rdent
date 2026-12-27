package provider

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// ParsePrefix preserves the host bits this check needs to inspect.
var cidrHostBitsZero = stringCheck{
	described: "must be a CIDR prefix with all host bits zero, such as `10.0.0.0/24`",
	check: func(raw string) (string, string) {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return "Not a CIDR prefix",
				fmt.Sprintf("%q is not an address and prefix length, such as `10.0.0.0/24` or `::/0`.", raw)
		}
		if prefix.Masked() != prefix {
			return "CIDR prefix has host bits set",
				fmt.Sprintf("%q sets bits below its prefix length. The platform rejects it. Write %q.",
					raw, prefix.Masked())
		}
		return "", ""
	},
}

var portRange = stringCheck{
	described: "must be a port (`\"80\"`) or an inclusive range (`\"80-81\"`)",
	check: func(raw string) (string, string) {
		low, high, isRange := strings.Cut(raw, "-")
		lowPort, err := parsePort(low)
		if err != nil {
			return "Not a port range", err.Error()
		}
		if !isRange {
			return "", ""
		}
		highPort, err := parsePort(high)
		if err != nil {
			return "Not a port range", err.Error()
		}
		if highPort < lowPort {
			return "Port range runs backwards",
				fmt.Sprintf("%q ends below where it starts, so it matches no port. Write %q.",
					raw, fmt.Sprintf("%d-%d", highPort, lowPort))
		}
		return "", ""
	},
}

var portDigits = regexp.MustCompile(`^[0-9]{1,5}$`)

func parsePort(s string) (int, error) {
	if !portDigits.MatchString(s) {
		return 0, fmt.Errorf("%q is not a port number", s)
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("%q is not a port number", s)
	}
	if n < 0 || n > 65535 {
		return 0, fmt.Errorf("port %d is outside 0-65535", n)
	}
	return n, nil
}

func forgetPlatformOwned(ctx context.Context, attribute, owned string, state tfsdk.State, diags *diag.Diagnostics) bool {
	value, ok := platformOwner(ctx, attribute, owned, state)
	if !ok {
		return false
	}
	diags.AddWarning(
		"Stopped tracking a platform-owned object rather than deleting it",
		fmt.Sprintf("`%s` is %q, so the platform provisioned this object and the tenant API "+
			"rejects any delete. Terraform has removed it from state and the object still "+
			"exists. It goes away when whatever owns it does.", attribute, value),
	)
	return true
}

func platformOwner(ctx context.Context, attribute, owned string, state tfsdk.State) (string, bool) {
	if state.Raw.IsNull() {
		return "", false
	}
	var value types.String
	if d := state.GetAttribute(ctx, path.Root(attribute), &value); d.HasError() {
		return "", false
	}
	if value.IsNull() || value.ValueString() == "" {
		return "", false
	}
	if owned != "" && value.ValueString() != owned {
		return "", false
	}
	return value.ValueString(), true
}

var urlSafeIdentifier = stringCheck{
	described: "must be lower-case letters, digits and hyphens, starting with a letter and not " +
		"ending with a hyphen (`[a-z]([-a-z0-9]*[a-z0-9])?`), because it becomes a segment of a request URL",
	check: func(raw string) (string, string) {
		if pathSegment.MatchString(raw) {
			return "", ""
		}
		return "Not a valid identifier",
			fmt.Sprintf("%q has to match `[a-z]([-a-z0-9]*[a-z0-9])?`: lower-case letters, digits and "+
				"hyphens, starting with a letter. It becomes a segment of the request URL, and a "+
				"value carrying `.`, `..`, `/`, `?` or `#` rewrites that URL instead of filling "+
				"the segment.", raw)
	},
}

var positiveDuration = stringCheck{
	described: "must be a positive duration of hours, minutes or seconds, such as `45m`, `2h` or `1h30m`",
	check: func(raw string) (string, string) {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return "", ""
		}
		return "Not a usable timeout",
			fmt.Sprintf("%q isn't a positive duration. Write one such as `45m`, `2h` or `1h30m`. Leave the "+
				"entry out to use the provider's `operation_timeout` instead.", raw)
	},
}
