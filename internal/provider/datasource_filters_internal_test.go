package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestTagsMatchEveryPairAskedFor(t *testing.T) {
	t.Parallel()

	have := map[string]string{"env": "prod", "team": "ml"}
	for _, tc := range []struct {
		name string
		want map[string]string
		ok   bool
	}{
		{"nothing asked", nil, true},
		{"an empty map asked", map[string]string{}, true},
		{"one pair present", map[string]string{"env": "prod"}, true},
		{"every pair present", map[string]string{"env": "prod", "team": "ml"}, true},
		{"a value differs", map[string]string{"env": "dev"}, false},
		{"a key is missing", map[string]string{"owner": "ml"}, false},
		{"one of two differs", map[string]string{"env": "prod", "team": "infra"}, false},
		{"an empty value is still a value", map[string]string{"env": ""}, false},
	} {
		if got := tagsMatch(tc.want, have); got != tc.ok {
			t.Errorf("%s: tagsMatch(%v) = %v, want %v", tc.name, tc.want, got, tc.ok)
		}
	}
	if tagsMatch(map[string]string{"env": "prod"}, nil) {
		t.Error("an object with no tags matched a tag filter")
	}
}

func TestTheFilterKeepsOnlyWhatMatchesEveryPart(t *testing.T) {
	t.Parallel()

	prod := "prod-gpu"
	lab := "lab-gpu"
	subject := func(name *string, state string, tags map[string]string) filterSubject {
		return filterSubject{displayName: name, state: state, tags: tags}
	}
	for _, tc := range []struct {
		name   string
		filter objectFilter
		in     filterSubject
		keep   bool
	}{
		{"no filter keeps everything", objectFilter{}, subject(nil, "", nil), true},
		{"unanchored regex", objectFilter{displayName: regexp.MustCompile("gpu")}, subject(&prod, "", nil), true},
		{"anchored regex refuses a later match", objectFilter{displayName: regexp.MustCompile("^gpu")}, subject(&prod, "", nil), false},
		{"anchored regex", objectFilter{displayName: regexp.MustCompile("^prod-")}, subject(&prod, "", nil), true},
		{"regex against another name", objectFilter{displayName: regexp.MustCompile("^prod-")}, subject(&lab, "", nil), false},
		{"regex against no display name", objectFilter{displayName: regexp.MustCompile(".*")}, subject(nil, "", nil), false},
		{"state matches", objectFilter{state: "active"}, subject(nil, "active", nil), true},
		{"state differs", objectFilter{state: "active"}, subject(nil, "failed", nil), false},
		{"state unknown to the platform", objectFilter{state: "active"}, subject(nil, "", nil), false},
		{"tags match", objectFilter{tags: map[string]string{"env": "prod"}}, subject(nil, "", map[string]string{"env": "prod"}), true},
		{"tags differ", objectFilter{tags: map[string]string{"env": "prod"}}, subject(nil, "", map[string]string{"env": "lab"}), false},
		{
			"every part has to hold",
			objectFilter{displayName: regexp.MustCompile("^prod-"), state: "active", tags: map[string]string{"env": "prod"}},
			subject(&prod, "failed", map[string]string{"env": "prod"}),
			false,
		},
	} {
		if got := tc.filter.keeps(tc.in); got != tc.keep {
			t.Errorf("%s: keeps = %v, want %v", tc.name, got, tc.keep)
		}
	}
}

// The catalog reads project only the rows the filter keeps, in order, read an
// empty result as an empty list, and stop at the first row they can't project.
func TestKeptEntriesProjectWhatTheFilterKeeps(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rows := []string{"prod-a", "lab-b", "prod-c"}
	byName := func(name string) filterSubject { return filterSubject{displayName: &name} }
	project := func(_ context.Context, name string) (string, diag.Diagnostics) {
		return strings.ToUpper(name), nil
	}

	got, diags := keptEntries(ctx, objectFilter{displayName: regexp.MustCompile("^prod-")}, rows, byName, project)
	if diags.HasError() || strings.Join(got, ",") != "PROD-A,PROD-C" {
		t.Errorf("kept %q (%v), want PROD-A,PROD-C", got, diags)
	}

	got, diags = keptEntries(ctx, objectFilter{displayName: regexp.MustCompile("^none")}, rows, byName, project)
	if diags.HasError() || got == nil || len(got) != 0 {
		t.Errorf("a filter that keeps nothing gave %#v (%v), want an empty list", got, diags)
	}

	var projected []string
	failing := func(_ context.Context, name string) (string, diag.Diagnostics) {
		projected = append(projected, name)
		var d diag.Diagnostics
		if name == "lab-b" {
			d.AddError("unreadable row", name)
		}
		return name, d
	}
	if got, diags := keptEntries(ctx, objectFilter{}, rows, byName, failing); !diags.HasError() || got != nil {
		t.Errorf("a failed projection gave %q (%v), want the error and no rows", got, diags)
	}
	if strings.Join(projected, ",") != "prod-a,lab-b" {
		t.Errorf("projected %q, want it to stop after lab-b", projected)
	}
}

func TestABadRegexIsRefusedAtPlan(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		value types.String
		bad   bool
	}{
		{types.StringValue("^prod-[0-9]+$"), false},
		{types.StringValue(""), false},
		{types.StringValue("(unclosed"), true},
		{types.StringValue("a**"), true},
		{types.StringValue("^(?=prod)"), true},
		{types.StringNull(), false},
		{types.StringUnknown(), false},
	} {
		var resp validator.StringResponse
		validRegex.ValidateString(context.Background(), validator.StringRequest{
			Path: path.Root("display_name_regex"), ConfigValue: tc.value,
		}, &resp)
		if resp.Diagnostics.HasError() != tc.bad {
			t.Errorf("%s: error = %v, want %v", tc.value, resp.Diagnostics.Errors(), tc.bad)
		}
	}
}

func TestEveryPluralDataSourceFiltersOnWhatItsObjectsCarry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	for _, newDataSource := range (&aiProvider{}).DataSources(ctx) {
		ds := newDataSource()
		var md datasource.MetadataResponse
		ds.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: ProviderTypeName}, &md)
		if !strings.HasSuffix(md.TypeName, "s") {
			continue
		}
		var s datasource.SchemaResponse
		ds.Schema(ctx, datasource.SchemaRequest{}, &s)

		checkPluralDataSourceFilters(ctx, t, md.TypeName, s.Schema.Attributes)
	}
}

func checkPluralDataSourceFilters(ctx context.Context, t *testing.T, typeName string, attrs map[string]schema.Attribute) {
	t.Helper()
	for listName, a := range attrs {
		list, ok := a.(schema.ListNestedAttribute)
		if !ok || !list.Computed {
			continue
		}
		checkCarriedFilters(ctx, t, typeName, listName, list.NestedObject.Attributes, attrs)
	}
}

func checkCarriedFilters(ctx context.Context, t *testing.T, typeName, listName string, carried, attrs map[string]schema.Attribute) {
	t.Helper()
	for field, filter := range map[string]string{
		"display_name": "display_name_regex",
		"tags":         "tags",
		"state":        "state",
		"status":       "status",
	} {
		if _, has := carried[field]; !has {
			continue
		}
		got, has := attrs[filter]
		if !has {
			t.Errorf("%s: `%s` carries `%s` but there's no `%s` filter", typeName, listName, field, filter)
			continue
		}
		checkPluralDataSourceFilter(ctx, t, typeName, filter, got)
	}
}

func checkPluralDataSourceFilter(ctx context.Context, t *testing.T, typeName, filter string, got schema.Attribute) {
	t.Helper()
	if !got.IsOptional() || got.IsRequired() || got.IsComputed() {
		t.Errorf("%s: `%s` has to be Optional only", typeName, filter)
	}
	if re, ok := got.(schema.StringAttribute); ok && filter == "display_name_regex" {
		var resp validator.StringResponse
		for _, v := range re.Validators {
			v.ValidateString(ctx, validator.StringRequest{
				Path: path.Root(filter), ConfigValue: types.StringValue("(prod"),
			}, &resp)
		}
		if !resp.Diagnostics.HasError() {
			t.Errorf("%s: `%s` takes `(prod` at plan time", typeName, filter)
		}
	}
	if !strings.Contains(got.GetMarkdownDescription(), "Filtered") &&
		!strings.Contains(got.GetMarkdownDescription(), "Sent to the platform") {
		t.Errorf("%s: `%s` doesn't say where it's filtered: %q", typeName, filter, got.GetMarkdownDescription())
	}
}

func TestTheNetworksFilterAfterReadingEveryPage(t *testing.T) {
	t.Parallel()

	row := func(id, name, state string, tags map[string]any) map[string]any {
		return map[string]any{
			"id": id, "type": "evpn", "displayName": name, "state": state, "tags": tags,
			"selfLink": "/v1/regions/test/projects/test/networking/networks/" + id,
		}
	}
	rows := []any{
		row("a", "prod-a", "active", map[string]any{"env": "lab"}),
		row("b", "lab-b", "active", map[string]any{"env": "prod"}),
		row("c", "prod-c", "failed", map[string]any{"env": "prod"}),
		row("d", "prod-d", "active", map[string]any{"env": "prod", "team": "ml"}),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "2" {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"networks": rows[2:], "totalCount": 4})
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"networks": rows[:2], "totalCount": 4})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &networksDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{
			"tags":               tfTags(map[string]string{"env": "prod"}),
			"display_name_regex": str("^prod-"),
			"state":              str("active"),
		})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var got networksModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if len(got.Networks) != 1 || got.Networks[0].ID.ValueString() != "d" {
		t.Fatalf("kept %v, want only d", got.Networks)
	}
	ids := got.IDs
	if len(ids) != 1 || ids[0] != "d" {
		t.Errorf("ids = %v, want [d] at the same positions as networks", ids)
	}
	tags := map[string]string{}
	resp.Diagnostics.Append(got.Networks[0].Tags.ElementsAs(context.Background(), &tags, false)...)
	if tags["team"] != "ml" || tags["env"] != "prod" {
		t.Errorf("the kept network's tags read as %v", tags)
	}
}

func TestAStateTheListTakesReachesThePlatform(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		query string
		set   map[string]tftypes.Value
		body  map[string]any
		ds    func(*Meta) datasource.DataSource
		count func(t *testing.T, resp datasource.ReadResponse) int
	}{
		{
			name:  "security groups",
			query: "state=active",
			set:   map[string]tftypes.Value{"state": str("active")},
			body: map[string]any{"totalCount": 2, "securityGroups": []any{
				map[string]any{"id": "a", "state": "active", "tags": map[string]any{}},
				map[string]any{"id": "b", "state": "failed", "tags": map[string]any{}},
			}},
			ds: func(m *Meta) datasource.DataSource {
				return &securityGroupsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			count: func(_ *testing.T, resp datasource.ReadResponse) int {
				var got securityGroupsModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				return len(got.SecurityGroups)
			},
		},
		{
			name:  "instances",
			query: "inStates=running",
			set:   map[string]tftypes.Value{"state": str("running")},
			body: map[string]any{"instances": []any{
				map[string]any{"id": "inst-a", "state": "running"},
				map[string]any{"id": "inst-b", "state": "stopped"},
			}},
			ds: func(m *Meta) datasource.DataSource {
				return &instancesDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			count: func(_ *testing.T, resp datasource.ReadResponse) int {
				var got instancesModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				return len(got.Instances)
			},
		},
		{
			name:  "projects",
			query: "status=active",
			set:   map[string]tftypes.Value{"status": str("active")},
			body: map[string]any{"totalCount": 2, "projects": []any{
				map[string]any{"id": "a", "organizationId": "o", "status": "active"},
				map[string]any{"id": "b", "organizationId": "o", "status": "suspended"},
			}},
			ds: func(m *Meta) datasource.DataSource {
				return &projectsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			count: func(_ *testing.T, resp datasource.ReadResponse) int {
				var got projectsModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				return len(got.Projects)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var query atomic.Value
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query.Store(r.URL.RawQuery)
				writeTestJSON(t, w, http.StatusOK, tc.body)
			}))
			t.Cleanup(server.Close)

			resp := readTestDataSource(t, tc.ds(testClusterMeta(t, server.URL, time.Minute)), tc.set)
			if resp.Diagnostics.HasError() {
				t.Fatalf("read: %v", resp.Diagnostics.Errors())
			}
			if q := fmt.Sprint(query.Load()); !strings.Contains(q, tc.query) {
				t.Errorf("the request %q doesn't carry %s", q, tc.query)
			}
			if n := tc.count(t, resp); n != 1 {
				t.Errorf("kept %d rows, want the one the filter names", n)
			}
		})
	}
}

func TestAskingForDeprecatedClusterTypesAsksThePlatformForThem(t *testing.T) {
	t.Parallel()

	var query atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query.Store(r.URL.RawQuery)
		writeTestJSON(t, w, http.StatusOK, map[string]any{"clusterTypes": []any{
			map[string]any{"id": "old", "displayName": "Old", "status": "deprecated"},
			map[string]any{"id": "new", "displayName": "New", "status": "available"},
		}})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &clusterTypesDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{"status": str("deprecated")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	if q := fmt.Sprint(query.Load()); !strings.Contains(q, "includeDeprecated=true") {
		t.Errorf("the request %q doesn't ask for deprecated types", q)
	}
	var got clusterTypesModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if len(got.ClusterTypes) != 1 || got.ClusterTypes[0].ID.ValueString() != "old" {
		t.Errorf("kept %v, want only old", got.ClusterTypes)
	}
}

func TestTheVersionNameFilterRunsBeforeEachVersionIsRead(t *testing.T) {
	t.Parallel()

	const a, b = "00000000-0000-4000-8000-00000000000a", "00000000-0000-4000-8000-00000000000b"
	var reads []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/versions") {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"versions": []any{
				map[string]any{"versionId": a, "version": 1, "displayName": "GPU v1", "status": "available"},
				map[string]any{"versionId": b, "version": 2, "displayName": "CPU v2", "status": "available"},
			}})
			return
		}
		mu.Lock()
		reads = append(reads, r.URL.Path)
		mu.Unlock()
		writeTestJSON(t, w, http.StatusOK, map[string]any{
			"id": "gpu", "displayName": "GPU v1", "status": "available",
			"selfLink": "/v1/regions/test/cluster-types/gpu/versions/" + a,
		})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, &clusterTypeVersionsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}},
		map[string]tftypes.Value{"cluster_type": str("gpu"), "display_name_regex": str("^GPU")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	sort.Strings(reads)
	if len(reads) != 1 || !strings.HasSuffix(reads[0], a) {
		t.Errorf("read versions %v, want only the one the filter keeps", reads)
	}
}

func TestTheSubscriptionsFilterOnIsActive(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{"subscriptions": []any{
			map[string]any{"id": "0f8fad5b-d9cb-469f-a165-70867728950a", "url": "https://a.example", "is_active": true},
			map[string]any{"id": "0f8fad5b-d9cb-469f-a165-70867728950b", "url": "https://b.example", "is_active": false},
			map[string]any{"id": "0f8fad5b-d9cb-469f-a165-70867728950c", "url": "https://c.example"},
		}})
	}))
	t.Cleanup(server.Close)
	meta := testClusterMeta(t, server.URL, time.Minute)

	for flag, want := range map[bool]string{true: "https://a.example", false: "https://b.example"} {
		resp := readTestDataSource(t, &webhookSubscriptionsDataSource{dataSourceBase: dataSourceBase{meta: meta}},
			map[string]tftypes.Value{"is_active": tftypes.NewValue(tftypes.Bool, flag)})
		if resp.Diagnostics.HasError() {
			t.Fatalf("read: %v", resp.Diagnostics.Errors())
		}
		var got webhookSubscriptionsModel
		resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
		views := got.Subscriptions
		if len(views) != 1 || views[0].URL.ValueString() != want {
			t.Errorf("is_active = %v kept %v, want only %s", flag, views, want)
		}
	}
}

func TestEveryListReportsNoTagsAsNull(t *testing.T) {
	t.Parallel()

	token := map[string]any{createTokenTag(): "t"}
	for _, tc := range []listTagsCase{
		{
			name: "networks", key: "networks",
			rows: []any{
				map[string]any{"id": "a", "type": "evpn", "tags": map[string]any{}},
				map[string]any{"id": "b", "type": "evpn", "tags": token},
			},
			ds: func(m *Meta) datasource.DataSource {
				return &networksDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			tags: func(_ *testing.T, resp datasource.ReadResponse) []types.Map {
				var got networksModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				var out []types.Map
				for _, n := range got.Networks {
					out = append(out, n.Tags)
				}
				return out
			},
		},
		{
			name: "subnets", key: "subnets",
			rows: []any{
				map[string]any{"id": "a", "prefixLength": 24, "tags": map[string]any{}},
				map[string]any{"id": "b", "prefixLength": 24, "tags": token},
			},
			ds: func(m *Meta) datasource.DataSource {
				return &subnetsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			set: map[string]tftypes.Value{"network": str("n")},
			tags: func(_ *testing.T, resp datasource.ReadResponse) []types.Map {
				var got subnetsModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				var out []types.Map
				for _, n := range got.Subnets {
					out = append(out, n.Tags)
				}
				return out
			},
		},
		{
			name: "security groups", key: "securityGroups",
			rows: []any{
				map[string]any{"id": "a", "tags": map[string]any{}},
				map[string]any{"id": "b", "tags": token},
			},
			ds: func(m *Meta) datasource.DataSource {
				return &securityGroupsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			tags: func(_ *testing.T, resp datasource.ReadResponse) []types.Map {
				var got securityGroupsModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				var out []types.Map
				for _, n := range got.SecurityGroups {
					out = append(out, n.Tags)
				}
				return out
			},
		},
		{
			name: "peerings", key: "peerings",
			rows: []any{
				map[string]any{"id": "a", "tags": map[string]any{}},
				map[string]any{"id": "b", "tags": token},
			},
			ds: func(m *Meta) datasource.DataSource {
				return &vpcPeeringsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			set: map[string]tftypes.Value{"vpc": str("v")},
			tags: func(_ *testing.T, resp datasource.ReadResponse) []types.Map {
				var got vpcPeeringsModel
				resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
				var out []types.Map
				for _, n := range got.Peerings {
					out = append(out, n.Tags)
				}
				return out
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkNullListTags(t, tc)
		})
	}
}

type listTagsCase struct {
	name string
	key  string
	rows []any
	ds   func(*Meta) datasource.DataSource
	set  map[string]tftypes.Value
	tags func(t *testing.T, resp datasource.ReadResponse) []types.Map
}

func checkNullListTags(t *testing.T, tc listTagsCase) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(t, w, http.StatusOK, map[string]any{tc.key: tc.rows, "totalCount": len(tc.rows)})
	}))
	t.Cleanup(server.Close)

	resp := readTestDataSource(t, tc.ds(testClusterMeta(t, server.URL, time.Minute)), tc.set)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	got := tc.tags(t, resp)
	if len(got) != 2 {
		t.Fatalf("read %d rows, want 2", len(got))
	}
	for i, m := range got {
		if !m.IsNull() {
			t.Errorf("row %d: tags read as %v, want null", i, m)
		}
	}
}

func TestATagsFilterWithANullValueIsAPlanError(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	filterAttr := tagsFilterAttribute("networks")
	for _, tc := range []struct {
		value types.Map
		bad   bool
	}{
		{types.MapValueMust(types.StringType, map[string]attr.Value{"env": types.StringValue("prod")}), false},
		{types.MapValueMust(types.StringType, map[string]attr.Value{"env": types.StringNull()}), true},
		{types.MapValueMust(types.StringType, map[string]attr.Value{"env": types.StringUnknown()}), false},
		{types.MapNull(types.StringType), false},
	} {
		var resp validator.MapResponse
		for _, v := range filterAttr.Validators {
			v.ValidateMap(ctx, validator.MapRequest{Path: path.Root("tags"), ConfigValue: tc.value}, &resp)
		}
		if resp.Diagnostics.HasError() != tc.bad {
			t.Errorf("%v: error = %v, want %v", tc.value, resp.Diagnostics.Errors(), tc.bad)
		}
	}
}

func TestDeprecatedStatusRefusesIncludeDeprecatedFalse(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ds := &clusterTypesDataSource{}
	var s datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &s)
	typ, ok := s.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("the schema is not an object")
	}
	for _, tc := range []struct {
		status  string
		include *bool
		bad     bool
	}{
		{"deprecated", ptr(false), true},
		{"deprecated", ptr(true), false},
		{"deprecated", nil, false},
		{"available", ptr(false), false},
		{"draft", ptr(false), false},
		{"bogus", ptr(false), false},
	} {
		vals := map[string]tftypes.Value{}
		for name, at := range typ.AttributeTypes {
			vals[name] = tftypes.NewValue(at, nil)
		}
		vals["status"] = str(tc.status)
		if tc.include != nil {
			vals["include_deprecated"] = tftypes.NewValue(tftypes.Bool, *tc.include)
		}
		var resp datasource.ValidateConfigResponse
		ds.ValidateConfig(ctx, datasource.ValidateConfigRequest{
			Config: tfsdk.Config{Raw: tftypes.NewValue(typ, vals), Schema: s.Schema},
		}, &resp)
		if resp.Diagnostics.HasError() != tc.bad {
			t.Errorf("status %s, include_deprecated %v: error = %v, want %v",
				tc.status, tc.include, resp.Diagnostics.Errors(), tc.bad)
		}
	}
}

func TestEnumProseReadsAsAList(t *testing.T) {
	for want, values := range map[string][]string{
		"`rw`":                           {"rw"},
		"`permit` or `deny`":             {"permit", "deny"},
		"`org`, `project` or `platform`": {"org", "project", "platform"},
	} {
		if got := enumProse(values); got != want {
			t.Errorf("enumProse(%q) = %s, want %s", values, got, want)
		}
	}
}
