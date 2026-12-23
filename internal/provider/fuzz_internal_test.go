package provider

import (
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

func FuzzImportID(f *testing.F) {
	for _, raw := range []string{
		"  my-cluster  ",
		"us-texas-1/demo/my-cluster",
		"",
		"us-texas-1//my-cluster",
		"..",
		".",
		"My-Cluster",
		"us-texas-1/demo/..",
		"us-texas-1/demo/a.b",
		"n1/s1",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		id, region, project, diags := importID(raw, ResourceName(clusterResourceSuffix))
		if diags.HasError() {
			return
		}
		formatted := id
		if region != "" || project != "" {
			formatted = region + "/" + project + "/" + id
		}
		if formatted != strings.TrimSpace(raw) {
			t.Fatalf("importID(%q) formatted as %q", raw, formatted)
		}
		againID, againRegion, againProject, again := importID(formatted, ResourceName(clusterResourceSuffix))
		if again.HasError() || againID != id || againRegion != region || againProject != project {
			t.Fatalf("round trip of %q returned %q, %q, %q, %v", formatted, againID, againRegion, againProject, again)
		}
	})
}

func FuzzNestedImportID(f *testing.F) {
	for _, raw := range []string{
		"n1/s1",
		"us-texas-1/demo/n1/s1",
		"",
		"n1",
		"n1//s1",
		"../s1",
		"n1/..",
		"n1/S1",
		"us-texas-1/demo/../s1",
		"us-texas-1/demo/n1/.",
		"us-texas-1/demo/n1/a%2fb",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		parent, id, region, project, diags := nestedImportID(raw, ResourceName(subnetResourceSuffix), "network", "n1/s1")
		if diags.HasError() {
			return
		}
		formatted := parent + "/" + id
		if region != "" || project != "" {
			formatted = region + "/" + project + "/" + formatted
		}
		if formatted != strings.TrimSpace(raw) {
			t.Fatalf("nestedImportID(%q) formatted as %q", raw, formatted)
		}
		againParent, againID, againRegion, againProject, again := nestedImportID(
			formatted, ResourceName(subnetResourceSuffix), "network", "n1/s1")
		if again.HasError() || againParent != parent || againID != id || againRegion != region || againProject != project {
			t.Fatalf("round trip of %q returned %q, %q, %q, %q, %v",
				formatted, againParent, againID, againRegion, againProject, again)
		}
	})
}

func FuzzClusterTypeReference(f *testing.F) {
	const base = "/v1/regions/us-texas-1/compute/cluster-types/"
	for _, raw := range []string{
		"gpu-training",
		"terraform-small-gb300",
		"",
		"/regions/us-texas-1/compute/cluster-types/gpu-training",
		"/v1/regions//compute/cluster-types/gpu-training",
		"/v1/regions/us/texas/compute/cluster-types/gpu-training",
		base,
		base + "gpu/training",
		base + "gpu-training/",
		base + "gpu-training/versions/",
		base + "gpu-training/versions/1/2",
		base + "gpu-training?v=1",
		base + "gpu-training#x",
		base + "gpu-training",
		base + "gpu-training/versions/3",
		"https://api.example.com" + base + "gpu-training",
		"https://api.example.com" + base + "gpu-training/versions/3",
		base + "gpu-training/versions/not-a-uuid",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		summary, _ := clusterTypeRefForm.check(raw)
		path, parseable := clusterTypeSentPath(raw)
		region, valid := clusterTypeURIRegion(path)
		if accepted := summary == ""; accepted != (parseable && valid) {
			t.Fatalf("validator accepted %t, parser returned parseable %t and valid %t for %q",
				accepted, parseable, valid, raw)
		}
		if summary != "" {
			return
		}
		if region == "" {
			t.Fatalf("accepted reference %q has an empty region", raw)
		}
		created := clusterTypeCreateRef(raw)
		if created != path {
			t.Fatalf("clusterTypeCreateRef(%q) = %q, want parsed path %q", raw, created, path)
		}
		if again, _ := clusterTypeRefForm.check(created); again != "" {
			t.Fatalf("parsed path %q was rejected: %s", created, again)
		}
		if again := clusterTypeCreateRef(created); again != created {
			t.Fatalf("create reference is not idempotent: %q became %q", created, again)
		}
	})
}

func FuzzCIDRHostBitsZero(f *testing.F) {
	for _, raw := range []string{
		"10.0.0.0/8",
		"2001:db8::/32",
		"0.0.0.0/0",
		"::/0",
		"10.0.0.5/32",
		"10.0.0.5/24",
		"2001:db8::1/32",
		"10.0.0.0",
		"10.0.0.0/33",
		"everywhere",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		summary, _ := cidrHostBitsZero.check(raw)
		prefix, err := netip.ParsePrefix(raw)
		if summary == "" {
			checkCIDRCanonical(t, raw, prefix, err)
			return
		}
		checkCIDRRejection(t, raw, summary, prefix, err)
	})
}

func checkCIDRCanonical(t *testing.T, raw string, prefix netip.Prefix, err error) {
	t.Helper()
	if err != nil || prefix != prefix.Masked() {
		t.Fatalf("validator accepted %q, parser returned %v and masked %v", raw, err, prefix.Masked())
	}
	if again, _ := cidrHostBitsZero.check(prefix.String()); again != "" {
		t.Fatalf("canonical prefix %q was rejected: %s", prefix, again)
	}
}

func checkCIDRRejection(t *testing.T, raw, summary string, prefix netip.Prefix, err error) {
	t.Helper()
	if err != nil {
		return
	}
	if prefix == prefix.Masked() {
		t.Fatalf("validator rejected valid prefix %q: %s", raw, summary)
	}
	masked := prefix.Masked().String()
	if again, _ := cidrHostBitsZero.check(masked); again != "" {
		t.Fatalf("masked prefix %q was rejected: %s", masked, again)
	}
}

func FuzzExcludeRange(f *testing.F) {
	for _, raw := range []string{
		"10.0.0.4",
		"10.0.0.0/29",
		"10.0.0.10-10.0.0.20",
		"10.0.0.10-10.0.0.10",
		"10.0.0.9/29",
		"10.0.0.300",
		"10.0.0.9-banana",
		"10.0.0.20-10.0.0.10",
		"10.0.0.10-2001:db8::20",
		"2001:db8::4",
		"2001:db8::/126",
		"2001:db8::10-2001:db8::20",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		parsedRange, parsed := parseAddrRange(raw)
		summary, _ := excludeRange.check(raw)
		valid := parsed && parsedRange.lo.Is4() && parsedRange.hi.Is4() && parsedRange.hi.Compare(parsedRange.lo) >= 0
		if accepted := summary == ""; accepted != valid {
			t.Fatalf("validator accepted %t, parsed %t with range %v for %q", accepted, parsed, parsedRange, raw)
		}
		ranges, ok := addressSet([]string{raw})
		if ok != parsed {
			t.Fatalf("parseAddrRange accepted %t, addressSet accepted %t for %q", parsed, ok, raw)
		}
		if parsed && (len(ranges) != 1 || ranges[0] != parsedRange) {
			t.Fatalf("addressSet(%q) = %v, want %v", raw, ranges, parsedRange)
		}
	})
}

func FuzzWebhookURL(f *testing.F) {
	for _, raw := range []string{
		"https://hooks.example.test/x",
		"http://localhost:8080/hooks",
		"ftp://alice:s3cr3t@example.com/hooks",
		"https://alice:s3cr3t@example.com/hooks%zz",
		"hooks.example.test/x",
		"ftp://example.com/hooks",
		"https:///hooks",
		"://example.com/hooks",
	} {
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		summary, detail := webhookURL.check(raw)
		u, err := url.Parse(raw)
		if accepted := summary == ""; accepted != webhookURLRulesAllow(u, err) {
			t.Fatalf("validator accepted %t, URL parser valid %t for %q: %v",
				accepted, webhookURLRulesAllow(u, err), raw, err)
		}
		if u != nil && u.User != nil {
			checkWebhookCredentialDiagnostic(t, raw, summary, detail, u)
		}
		if summary == "" {
			checkWebhookURLRoundTrip(t, u)
		}
	})
}

func webhookURLRulesAllow(u *url.URL, err error) bool {
	if err != nil || u == nil || u.User != nil {
		return false
	}
	if !u.IsAbs() || u.Host == "" || hasControlCharacter(u.Path) {
		return false
	}
	return u.Scheme == "http" || u.Scheme == schemeHTTPS
}

func checkWebhookCredentialDiagnostic(t *testing.T, raw, summary, detail string, u *url.URL) {
	t.Helper()
	if summary != "A URL with credentials in it" {
		t.Fatalf("credential URL %q returned summary %q", raw, summary)
	}
	assertWebhookDiagnosticOmits(t, summary+" "+detail, raw)
	redacted := *u
	if _, hasPassword := u.User.Password(); hasPassword {
		redacted.User = url.UserPassword("redacted-user", "redacted-password")
	} else {
		redacted.User = url.User("redacted-user")
	}
	redactedSummary, redactedDetail := webhookURL.check(redacted.String())
	if redactedSummary != summary || redactedDetail != detail {
		t.Fatalf("credential text changed the diagnostic for %q: (%q, %q) became (%q, %q)",
			raw, summary, detail, redactedSummary, redactedDetail)
	}
}

func checkWebhookURLRoundTrip(t *testing.T, u *url.URL) {
	t.Helper()
	if again, _ := webhookURL.check(u.String()); again != "" {
		t.Fatalf("formatted URL %q was rejected: %s", u, again)
	}
}

func assertWebhookDiagnosticOmits(t *testing.T, diagnostic string, values ...string) {
	t.Helper()
	for _, value := range values {
		if value != "" && strings.Contains(diagnostic, value) {
			t.Fatalf("diagnostic %q contains credential text %q", diagnostic, value)
		}
	}
}
