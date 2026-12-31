package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

const (
	ownedOrg        = "org-demo"
	ownedProjects   = "/v1/regions/global/organizations/" + ownedOrg + "/projects"
	ownedRegionPath = "/v1/regions/" + formalRegion
	ownersVPC       = "vpc-owner"
	// othersGroup is what a VPC that came later has attached.
	othersGroup = "others"
)

// quickProvider uses short waits for tests.
type quickProvider struct {
	*aiProvider
	t *testing.T
	// failureWindow is how long a failed object may still recover.
	failureWindow time.Duration
	// adoptOnly is the provider block's own `adopt_only`.
	adoptOnly bool
}

func (p *quickProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	meta, ok := resp.ResourceData.(*Meta)
	if !ok || meta == nil {
		p.t.Fatalf("provider configuration returned %T, want *Meta", resp.ResourceData)
	}
	meta.Wait.OwnedVPCWindow = 0
	meta.Wait.ProvisionalFailureWindow = p.failureWindow
	meta.adoptOnly = p.adoptOnly
}

// worldKind is one kind on the fake: its configuration without a name, and
// where its objects are.
type worldKind struct {
	suffix     string
	config     map[string]any
	collection string
	// parents makes what the object needs, in the cell's own project.
	parents func(p *ownedPlatform)
}

func worldKinds(project, id string) map[string]worldKind {
	scope := ownedRegionPath + "/projects/" + project
	clusterType := ownedRegionPath + "/compute/cluster-types/gpu-training"
	scoped := func(more map[string]any) map[string]any {
		out := map[string]any{nameRegion: formalRegion, nameProject: project}
		maps.Copy(out, more)
		return out
	}
	owner := func(p *ownedPlatform) {
		p.must(http.MethodPost, scope+"/compute/clusters", map[string]any{"id": "owner", "clusterType": clusterType})
		p.await(scope+"/compute/clusters/owner", settledState)
	}
	ssh := map[string]any{
		"name": "ssh", "action": "permit", "protocol": "tcp", "source_prefix": "203.0.113.0/24",
		"destination_prefix": "0.0.0.0/0", "destination_port_range": "22",
	}
	return map[string]worldKind{
		ownership.Cluster: {
			suffix: clusterResourceSuffix, collection: scope + "/compute/clusters",
			config: scoped(map[string]any{"cluster_type": clusterType}),
		},
		ownership.InstanceGroup: {
			suffix: instanceGroupResourceSuffix, collection: scope + "/compute/instance-groups",
			config: scoped(map[string]any{
				"cluster_type": clusterType, "node_pool": map[string]any{"gpu-workers": map[string]any{"size": 1}},
			}),
		},
		ownership.FileStore: {
			suffix: fileStoreResourceSuffix, collection: scope + "/storage/file-stores",
			config: scoped(map[string]any{"share_type": "general", "capacity_gib": 1024}),
		},
		ownership.Network: {
			suffix: networkResourceSuffix, collection: scope + "/networking/networks",
			config: scoped(map[string]any{"evpn": map[string]any{"service_type": "l3vpn", "vlan_id": "auto"}}),
		},
		ownership.Subnet: {
			suffix: subnetResourceSuffix, collection: scope + "/networking/networks/parent/subnets",
			config: scoped(map[string]any{
				"network": "parent", "address_pool": ownedRegionPath + "/networking/address-pools/tenant", "prefix_length": 24,
			}),
			parents: func(p *ownedPlatform) {
				p.must(http.MethodPost, scope+"/networking/networks",
					map[string]any{"id": "parent", "type": "evpn", "evpn": map[string]any{"type": "l3vpn"}})
				p.await(scope+"/networking/networks/parent", settledState)
			},
		},
		ownership.SecurityGroup: {
			suffix: securityGroupResourceSuffix, collection: scope + "/networking/security-groups",
			config: scoped(map[string]any{"ingress": []any{ssh}}),
		},
		ownership.VPCPeering: {
			suffix: vpcPeeringResourceSuffix, collection: scope + "/networking/vpcs/" + ownersVPC + "/peerings",
			config: scoped(map[string]any{
				"vpc": ownersVPC, "remote_vpc": ownedRegionPath + "/projects/other/networking/vpcs/vpc-inference",
			}),
			parents: owner,
		},
		ownership.VPCSecurityGroups: {
			suffix: vpcSecurityGroupsResourceSuffix, collection: scope + "/networking/vpcs",
			config: scoped(map[string]any{"vpc": ownersVPC, "security_groups": []any{"guard"}}),
			parents: func(p *ownedPlatform) {
				owner(p)
				for _, id := range []string{"guard", othersGroup} {
					p.must(http.MethodPost, scope+"/networking/security-groups", map[string]any{
						"id": id, "rules": map[string]any{"ingress": []any{}, "egress": []any{}},
					})
					p.await(scope+"/networking/security-groups/"+id, settledState)
				}
			},
		},
		ownership.Webhook: {
			suffix: webhookSubscriptionResourceSuffix, collection: "/v1/regions/global/notifications/webhooks",
			config: map[string]any{
				"url": "https://hooks.example.test/" + id, "event_types": []any{"io.k0rdent.cluster.ready.v1"},
				nameSecretWO: strings.Repeat("0123456789abcdef", 4), "secret_wo_version": 1,
			},
		},
		ownership.Project: {
			suffix: projectResourceSuffix, collection: ownedProjects,
			config: map[string]any{"organization_id": ownedOrg, nameRegion: formalRegion},
		},
	}
}

// ownedWorld models one cell of the table, including its platform, its
// configuration, and its row.
type ownedWorld struct {
	t    *testing.T
	cell ownership.Cell
	p    *ownedPlatform
	kind worldKind
	// n distinguishes this case's resource names from those in other cases.
	n int
	// id is the configured name, if any.
	id string
	// at stores the live object's ID and uid stores its UID.
	at, uid string
	config  map[string]any
	row     *coreRow
	// cli runs the cell's command on that binary instead of the model.
	cli string
	// between runs between a plan and its apply, if it's set.
	between func()
	// window is how long a failed object may still recover.
	window time.Duration
	// skipRefresh corresponds to `-refresh=false`. createFirst selects
	// `create_before_destroy`, which only the CLI supports. adoptOnly records
	// the provider block's adoption setting.
	skipRefresh, createFirst, adoptOnly bool
	// replace is `-replace` with the address. triggered is a
	// `replace_triggered_by` whose resource changes, which only the CLI knows.
	replace, triggered bool
	// defaults are the provider block's `default_tags`.
	defaults map[string]any
	// applying is set once a plan was made. A later value is known from then on.
	applying bool
}

func newOwnedWorld(t *testing.T, cell ownership.Cell, n int, api *fake.Transport) *ownedWorld {
	t.Helper()
	id := fmt.Sprintf("thing-%d", n)
	w := &ownedWorld{t: t, cell: cell, n: n, id: id, at: id, p: newOwnedPlatform(t, api), window: time.Second}
	if cell.Kind.Name == ownership.Cluster {
		// The window of a failure is over, unless the cell says otherwise.
		w.window = time.Nanosecond
	}
	w.kind = worldKinds(fmt.Sprintf("cell-%d", n), id)[cell.Kind.Name]
	if cell.Kind.Name == ownership.VPCSecurityGroups {
		w.at = ownersVPC
	}
	if project, scoped := w.kind.config[nameProject]; scoped {
		w.p.must(http.MethodPost, ownedProjects, map[string]any{"id": project, nameRegion: formalRegion})
	}
	if w.kind.parents != nil {
		w.kind.parents(w.p)
	}
	return w
}

func (w *ownedWorld) provider() *quickProvider {
	id, secret := w.p.api.ServiceAccount()
	return &quickProvider{t: w.t, failureWindow: w.window, adoptOnly: w.adoptOnly, aiProvider: &aiProvider{version: "test", lookupEnv: envMap(map[string]string{
		EnvVar(envClientID): id, EnvVar(envClientSecret): secret,
	})}}
}

// planned runs between plan and apply. For a failing create, it shortens the
// recovery window to simulate time spent waiting.
func (w *ownedWorld) planned() {
	w.applying = true
	if w.cell.Live == ownership.FailingCreate {
		w.window = time.Nanosecond
	}
	if w.between != nil {
		w.between()
	}
}

// skipCaseTableUnderRace skips tests with hundreds of independent cases. The
// race detector makes them take longer than the unit test limit.
func skipCaseTableUnderRace(t *testing.T) {
	t.Helper()
	if raceEnabled {
		t.Skip("make test-case-tables runs this test without the race detector")
	}
}

type ownershipSchemas struct {
	response      *tfprotov6.GetProviderSchemaResponse
	resourceTypes map[string]tftypes.Type
}

// The provider and resource schemas are independent of the cell's
// configuration. Share the response and its types read-only.
var loadOwnershipSchemas = sync.OnceValues(func() (ownershipSchemas, error) {
	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		return ownershipSchemas{}, err
	}
	response, err := server.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		return ownershipSchemas{}, err
	}
	if errs := diagnosticErrors(response.Diagnostics); len(errs) > 0 {
		return ownershipSchemas{}, fmt.Errorf("get provider schema: %v", errs)
	}
	types := make(map[string]tftypes.Type, len(response.ResourceSchemas))
	for name, schema := range response.ResourceSchemas {
		types[name] = schema.ValueType()
	}
	return ownershipSchemas{response: response, resourceTypes: types}, nil
})

func ownershipSchema(t *testing.T) ownershipSchemas {
	t.Helper()
	schemas, err := loadOwnershipSchemas()
	if err != nil {
		t.Fatal(err)
	}
	return schemas
}

// legacyRowsServer uses the released server's recovery logic for v0.1.0 rows.
// It skips redaction because the cost grows with each secret the process has
// seen. CLI tests use the full server.
type legacyRowsServer struct {
	tfprotov6.ProviderServer
	schema *tfprotov6.GetProviderSchemaResponse
	rows   *legacyRows
}

func (w *ownedWorld) withLegacyRows(s tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	schemas := ownershipSchema(w.t)
	// Each server still tracks its own legacy warnings.
	return legacyRowsServer{
		ProviderServer: s,
		schema:         schemas.response,
		rows:           &legacyRows{types: schemas.resourceTypes},
	}
}

func (s legacyRowsServer) GetProviderSchema(context.Context, *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	return s.schema, nil
}

func (s legacyRowsServer) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	return s.rows.read(ctx, s.ProviderServer, req)
}

func (s legacyRowsServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	return s.rows.plan(ctx, s.ProviderServer, req)
}

func (s legacyRowsServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	return s.rows.apply(ctx, s.ProviderServer, req)
}

// core is Terraform with the world's configuration as it is now.
func (w *ownedWorld) core() ownershipCore {
	return ownershipCore{t: w.t, between: w.planned, skipRefresh: w.skipRefresh, force: w.replace, start: func() *protocolRun {
		run := newProtocolRunWithProviderWrapper(w.t, w.p.url, w.kind.suffix, nil, nil, w.provider(), w.withLegacyRows)
		run.config = tfValue(w.t, "", run.obj, w.configNow())
		w.giveDefaults(run)
		return run
	}}
}

// liveObjects lists the resource type's objects in this case's scope. In the
// fake, reading an individual object advances its operation.
// Listing objects doesn't.
func (w *ownedWorld) liveObjects() []map[string]any {
	w.t.Helper()
	list := w.kind.collection + "?limit=100&offset=0"
	switch w.cell.Kind.Name {
	case ownership.Project:
		list = "/v1/regions/global/projects?limit=100&search=" + w.at
	case ownership.Webhook:
		list = w.kind.collection
	}
	status, raw := w.p.call(http.MethodGet, list, nil)
	var page map[string]json.RawMessage
	if err := json.Unmarshal(raw, &page); err != nil || status != http.StatusOK {
		w.t.Fatalf("list %s: %d %v %s", w.kind.collection, status, err, raw)
	}
	var out []map[string]any
	for _, field := range page {
		var items []map[string]any
		if json.Unmarshal(field, &items) == nil {
			out = append(out, items...)
		}
	}
	return out
}

// live is the object the cell is about, nil when it's gone.
func (w *ownedWorld) live() map[string]any {
	w.t.Helper()
	var sameURL map[string]any
	for _, o := range w.liveObjects() {
		if o["id"] == w.at {
			return o
		}
		// A webhook's ID is known only once a row has it.
		if w.cell.Kind.Name == ownership.Webhook && o["url"] == w.kind.config["url"] && sameURL == nil {
			sameURL = o
		}
	}
	return sameURL
}

// liveUID is the UID of the live object, "" when it's gone.
func (w *ownedWorld) liveUID() string {
	w.t.Helper()
	switch o := w.live(); {
	case o == nil:
		return ""
	case w.cell.Kind.Name == ownership.Webhook:
		return fmt.Sprint(o["id"])
	default:
		return fmt.Sprint(o["uid"])
	}
}

// liveState is the lifecycle state of the live object, "" without one.
func (w *ownedWorld) liveState() string {
	w.t.Helper()
	if state, ok := w.live()["state"].(string); ok {
		return state
	}
	return ""
}

func (w *ownedWorld) path() string { return w.kind.collection + "/" + w.at }

// tfValue is v as a value of typ, with null for what v leaves out.
func tfValue(t *testing.T, name string, typ tftypes.Type, v any) tftypes.Value {
	t.Helper()
	if v == nil || v == any(tftypes.UnknownValue) {
		return tftypes.NewValue(typ, v)
	}
	switch typ := typ.(type) {
	case tftypes.Object:
		return tfObject(t, name, typ, v)
	case tftypes.Map:
		set, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%s: %T isn't a map", name, v)
		}
		out := make(map[string]tftypes.Value, len(set))
		for key, item := range set {
			out[key] = tfValue(t, key, typ.ElementType, item)
		}
		return tftypes.NewValue(typ, out)
	case tftypes.List:
		return tftypes.NewValue(typ, tfValues(t, name, typ.ElementType, v))
	case tftypes.Set:
		return tftypes.NewValue(typ, tfValues(t, name, typ.ElementType, v))
	}
	return tftypes.NewValue(typ, v)
}

func tfObject(t *testing.T, name string, typ tftypes.Object, v any) tftypes.Value {
	t.Helper()
	set, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: %T isn't an object", name, v)
	}
	for key := range set {
		if _, known := typ.AttributeTypes[key]; !known {
			t.Fatalf("the schema has no `%s`", key)
		}
	}
	out := make(map[string]tftypes.Value, len(typ.AttributeTypes))
	for key, at := range typ.AttributeTypes {
		out[key] = tfValue(t, key, at, set[key])
	}
	return tftypes.NewValue(typ, out)
}

func tfValues(t *testing.T, name string, typ tftypes.Type, v any) []tftypes.Value {
	t.Helper()
	items, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: %T isn't a list", name, v)
	}
	out := make([]tftypes.Value, len(items))
	for i, item := range items {
		out[i] = tfValue(t, name, typ, item)
	}
	return out
}

// rowText is a string attribute of a row, "" when it's null.
func rowText(t *testing.T, row *coreRow, name string) string {
	t.Helper()
	var set map[string]tftypes.Value
	if err := row.value.As(&set); err != nil {
		t.Fatal(err)
	}
	v, known := set[name]
	if !known || v.IsNull() || !v.IsKnown() {
		return ""
	}
	var out string
	if err := v.As(&out); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}

// boundTo is the UID a row holds.
func (w *ownedWorld) boundTo(row *coreRow) string {
	w.t.Helper()
	if w.cell.Kind.Name == ownership.Webhook {
		return rowText(w.t, row, "id")
	}
	return rowText(w.t, row, "uid")
}
