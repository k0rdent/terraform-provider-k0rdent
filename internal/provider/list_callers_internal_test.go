package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type twoPageList struct {
	key, kind string
	mu        sync.Mutex
	asked     []string
}

func (l *twoPageList) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		l.mu.Lock()
		l.asked = append(l.asked, q.Get("pageToken")+"/"+q.Get("pageSize"))
		l.mu.Unlock()
		if q.Has("offset") || q.Has("limit") {
			t.Errorf("%s: sent offset paging on a cursor list: %s", l.key, r.URL.RawQuery)
		}
		row := func(id string) map[string]any {
			out := map[string]any{"id": id, "displayName": id}
			if l.kind != "" {
				out["type"] = l.kind
			}
			return out
		}
		body := map[string]any{l.key: []any{row("a")}, "nextPageToken": "p2"}
		if q.Get("pageToken") == "p2" {
			body = map[string]any{l.key: []any{row("b")}}
		}
		writeTestJSON(t, w, http.StatusOK, body)
	}))
	t.Cleanup(server.Close)
	return server
}

func readTestDataSource(t *testing.T, ds datasource.DataSource, set map[string]tftypes.Value) datasource.ReadResponse {
	t.Helper()
	ctx := context.Background()
	var s datasource.SchemaResponse
	ds.Schema(ctx, datasource.SchemaRequest{}, &s)
	typ, ok := s.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatal("the schema is not an object")
	}
	vals := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		vals[name] = tftypes.NewValue(at, nil)
	}
	for name, v := range set {
		vals[name] = v
	}
	raw := tftypes.NewValue(typ, vals)
	resp := datasource.ReadResponse{State: tfsdk.State{Raw: raw, Schema: s.Schema}}
	ds.Read(ctx, datasource.ReadRequest{Config: tfsdk.Config{Raw: raw, Schema: s.Schema}}, &resp)
	return resp
}

func TestEveryCursorListSendsTheCursorOn(t *testing.T) {
	cases := []struct {
		name, key, kind string
		ds              func(*Meta) datasource.DataSource
		set             map[string]tftypes.Value
		size            int
	}{
		{name: "instances", key: "instances", size: instancePageSize,
			ds: func(m *Meta) datasource.DataSource {
				return &instancesDataSource{dataSourceBase: dataSourceBase{meta: m}}
			}},
		{name: "peerings", key: "peerings",
			ds: func(m *Meta) datasource.DataSource {
				return &vpcPeeringsDataSource{dataSourceBase: dataSourceBase{meta: m}}
			},
			set: map[string]tftypes.Value{"vpc": str("v")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			size := catalogPageSize
			if tc.size != 0 {
				size = tc.size
			}
			want := []string{"/" + strconv.Itoa(size), "p2/" + strconv.Itoa(size)}
			list := &twoPageList{key: tc.key, kind: tc.kind}
			server := list.serve(t)
			resp := readTestDataSource(t, tc.ds(testClusterMeta(t, server.URL, time.Minute)), tc.set)
			if resp.Diagnostics.HasError() {
				t.Fatalf("read: %v", resp.Diagnostics.Errors())
			}
			if !slices.Equal(list.asked, want) {
				t.Errorf("asked for %v, want %v", list.asked, want)
			}
			var rows types.List
			resp.Diagnostics.Append(resp.State.GetAttribute(context.Background(), path.Root(tc.name), &rows)...)
			if got := len(rows.Elements()); got != 2 {
				t.Errorf("%s holds %d rows, want one from each page", tc.name, got)
			}
		})
	}
}

func TestTheKubeconfigListSendsTheCursorOn(t *testing.T) {
	list := &twoPageList{key: "kubeconfigs"}
	server := list.serve(t)
	items, err := readKubeconfigList(context.Background(), testClusterMeta(t, server.URL, time.Minute),
		clusterTarget{region: "test", project: "test"}, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{fmt.Sprintf("/%d", catalogPageSize), fmt.Sprintf("p2/%d", catalogPageSize)}; len(items) != 2 || !slices.Equal(list.asked, want) {
		t.Errorf("got %d records from %v, want 2 from %v", len(items), list.asked, want)
	}
}

type offsetList struct {
	key, kind string
	repeat    bool
	mu        sync.Mutex
	asked     []string
	cursor    int
}

func (l *offsetList) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offsetStyle := q.Has("offset") || q.Has("limit") || q.Has("includeTotal")
		cursorStyle := q.Has("pageToken") || q.Has("pageSize")
		l.mu.Lock()
		defer l.mu.Unlock()
		if offsetStyle && cursorStyle {
			writeTestJSON(t, w, http.StatusUnprocessableEntity, map[string]any{
				"error": map[string]any{"code": 422, "message": "validation"},
			})
			return
		}
		if !offsetStyle {
			l.cursor++
			writeTestJSON(t, w, http.StatusOK, map[string]any{l.key: []any{l.offsetRow("a"), l.offsetRow("b")}})
			return
		}
		l.asked = append(l.asked, q.Get("offset")+"/"+q.Get("limit"))
		rows := []any{}
		switch q.Get("offset") {
		case "0":
			rows = append(rows, l.offsetRow("a"))
		case "1":
			if l.repeat {
				rows = append(rows, l.offsetRow("a"))
			} else {
				rows = append(rows, l.offsetRow("b"))
			}
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{l.key: rows, "totalCount": 2})
	}))
	t.Cleanup(server.Close)
	return server
}

func (l *offsetList) offsetRow(id string) map[string]any {
	out := map[string]any{"id": id, "displayName": id}
	if l.kind != "" {
		out["type"] = l.kind
	}
	return out
}

var offsetCallers = []struct {
	name, key, kind string
	ds              func(*Meta) datasource.DataSource
	set             map[string]tftypes.Value
}{
	{name: "networks", key: "networks", kind: "evpn",
		ds: func(m *Meta) datasource.DataSource {
			return &networksDataSource{dataSourceBase: dataSourceBase{meta: m}}
		}},
	{name: "subnets", key: "subnets",
		ds: func(m *Meta) datasource.DataSource {
			return &subnetsDataSource{dataSourceBase: dataSourceBase{meta: m}}
		},
		set: map[string]tftypes.Value{"network": str("n")}},
	{name: "security_groups", key: "securityGroups",
		ds: func(m *Meta) datasource.DataSource {
			return &securityGroupsDataSource{dataSourceBase: dataSourceBase{meta: m}}
		}},
	{name: "vpcs", key: "vpcs",
		ds: func(m *Meta) datasource.DataSource { return &vpcsDataSource{dataSourceBase: dataSourceBase{meta: m}} }},
	{name: "address_pools", key: "addressPools",
		ds: func(m *Meta) datasource.DataSource {
			return &addressPoolsDataSource{dataSourceBase: dataSourceBase{meta: m}}
		}},
	{name: "organizations", key: "organizations",
		ds: func(m *Meta) datasource.DataSource {
			return &organizationsDataSource{dataSourceBase: dataSourceBase{meta: m}}
		}},
	{name: "cluster_types", key: "clusterTypes",
		ds: func(m *Meta) datasource.DataSource {
			return &clusterTypesDataSource{dataSourceBase: dataSourceBase{meta: m}}
		}},
}

func TestOrganizationListReadsOneRowResponsesPastFortyPages(t *testing.T) {
	const total = 41
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
		if err != nil {
			t.Errorf("offset: %v", err)
		}
		rows := []any{}
		if offset < total {
			rows = append(rows, map[string]any{"id": fmt.Sprintf("o-%02d", offset), "displayName": "organization"})
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"totalCount": total, "organizations": rows})
	}))
	t.Cleanup(server.Close)
	resp := readTestDataSource(t, &organizationsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics.Errors())
	}
	var rows types.List
	resp.Diagnostics.Append(resp.State.GetAttribute(context.Background(), path.Root("organizations"), &rows)...)
	if got := len(rows.Elements()); got != total {
		t.Errorf("organizations holds %d rows, want %d", got, total)
	}
	if calls != total {
		t.Errorf("%d calls, want one for each of %d rows", calls, total)
	}
}

func TestOrganizationListAtTheRowLimitWithoutATotal(t *testing.T) {
	const limit = 20_000
	organizations := make([]map[string]string, limit+1)
	for i := range organizations {
		organizations[i] = map[string]string{"id": fmt.Sprintf("org-%05d", i)}
	}
	read := func(t *testing.T, count int) (types.List, datasource.ReadResponse) {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			offset, offsetErr := strconv.Atoi(q.Get("offset"))
			size, sizeErr := strconv.Atoi(q.Get("limit"))
			if offsetErr != nil || sizeErr != nil || offset < 0 || offset > count || size < 1 {
				t.Errorf("unexpected paging parameters %v", q)
				http.Error(w, "invalid page", http.StatusBadRequest)
				return
			}
			rows := organizations[offset:min(offset+size, count)]
			writeTestJSON(t, w, http.StatusOK, map[string]any{"organizations": rows})
		}))
		t.Cleanup(server.Close)
		resp := readTestDataSource(t, &organizationsDataSource{dataSourceBase: dataSourceBase{meta: testClusterMeta(t, server.URL, time.Minute)}}, nil)
		var rows types.List
		if diags := resp.State.GetAttribute(t.Context(), path.Root("organizations"), &rows); diags.HasError() {
			t.Fatal(diags.Errors())
		}
		return rows, resp
	}

	t.Run("exact fill", func(t *testing.T) {
		rows, resp := read(t, limit)
		if got := len(rows.Elements()); got != limit || resp.Diagnostics.HasError() {
			t.Fatalf("read %d organizations with %v, want all %d", got, resp.Diagnostics, limit)
		}
	})
	t.Run("one extra row", func(t *testing.T) {
		rows, resp := read(t, limit+1)
		errs := resp.Diagnostics.Errors()
		if !rows.IsNull() || len(errs) == 0 || !strings.Contains(errs[0].Detail(), "after 20000 rows") {
			t.Fatalf("read %d organizations with %v, want a row limit error and no organizations", len(rows.Elements()), errs)
		}
	})
}

func TestEveryOffsetListSendsOffsetAndLimit(t *testing.T) {
	want := []string{"0/" + strconv.Itoa(catalogPageSize), "1/" + strconv.Itoa(catalogPageSize)}
	for _, tc := range offsetCallers {
		t.Run(tc.name, func(t *testing.T) {
			list := &offsetList{key: tc.key, kind: tc.kind}
			server := list.serve(t)
			resp := readTestDataSource(t, tc.ds(testClusterMeta(t, server.URL, time.Minute)), tc.set)
			if resp.Diagnostics.HasError() {
				t.Fatalf("read: %v", resp.Diagnostics.Errors())
			}
			if list.cursor != 0 {
				t.Errorf("%d requests went down the cursor path", list.cursor)
			}
			if !slices.Equal(list.asked, want) {
				t.Errorf("asked for %v, want %v", list.asked, want)
			}
			var rows types.List
			resp.Diagnostics.Append(resp.State.GetAttribute(context.Background(), path.Root(tc.name), &rows)...)
			if got := len(rows.Elements()); got != 2 {
				t.Errorf("%s holds %d rows, want one from each page", tc.name, got)
			}
		})
	}
}

func TestEveryOffsetListRefusesADuplicateCatalogShortOfItsCount(t *testing.T) {
	for _, tc := range offsetCallers {
		t.Run(tc.name, func(t *testing.T) {
			list := &offsetList{key: tc.key, kind: tc.kind, repeat: true}
			server := list.serve(t)
			resp := readTestDataSource(t, tc.ds(testClusterMeta(t, server.URL, time.Minute)), tc.set)
			if !resp.Diagnostics.HasError() {
				t.Fatal("a catalog with fewer unique rows than its reported count was returned")
			}
			if text := diagText(resp.Diagnostics); !strings.Contains(text, "could not be verified") {
				t.Errorf("read error does not report the unverified catalog: %s", text)
			}
		})
	}
}
