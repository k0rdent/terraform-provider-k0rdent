package provider

import (
	"context"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// adoptingServer is a provider with one resource, whose create registers nothing.
type adoptingServer struct {
	tfprotov6.ProviderServer
	during func(context.Context)
	diags  []*tfprotov6.Diagnostic
}

const adoptingType = "test_adopting"

var adoptingObject = tftypes.Object{AttributeTypes: map[string]tftypes.Type{"id": tftypes.String, adoptUIDAttribute: tftypes.String}}

func (s *adoptingServer) GetProviderSchema(context.Context, *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	block := &tfprotov6.SchemaBlock{Attributes: []*tfprotov6.SchemaAttribute{
		{Name: "id", Type: tftypes.String, Computed: true}, {Name: adoptUIDAttribute, Type: tftypes.String, Optional: true},
	}}
	return &tfprotov6.GetProviderSchemaResponse{ResourceSchemas: map[string]*tfprotov6.Schema{adoptingType: {Block: block}}}, nil
}

func (s *adoptingServer) ApplyResourceChange(ctx context.Context, _ *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	s.during(ctx)
	return &tfprotov6.ApplyResourceChangeResponse{Diagnostics: s.diags}, nil
}

// A create with `adopt_uid` holds up a delete of that object from before its own
// code runs, even if that code never registers the create.
func TestEveryCreateWithAnAdoptUIDIsRegistered(t *testing.T) {
	t.Parallel()
	const uid = "uid-one"
	row := func(adopt any) tftypes.Value {
		return tftypes.NewValue(adoptingObject, map[string]tftypes.Value{
			"id": tftypes.NewValue(tftypes.String, tftypes.UnknownValue), adoptUIDAttribute: tftypes.NewValue(tftypes.String, adopt),
		})
	}
	null := tftypes.NewValue(adoptingObject, nil)
	for name, tc := range map[string]struct {
		prior, planned tftypes.Value
		fails, settles bool
		during, after  deleteFate
	}{
		"create":                          {prior: null, planned: row(uid), during: beingTaken, after: goesOut},
		"create that fails":               {prior: null, planned: row(uid), fails: true, during: beingTaken, after: takeoverFailed},
		"create that settles, then fails": {prior: null, planned: row(uid), fails: true, settles: true, during: beingTaken, after: goesOut},
		"create of another":               {prior: null, planned: row("uid-two"), fails: true, during: goesOut, after: goesOut},
		"create without one":              {prior: null, planned: row(nil), fails: true, during: goesOut, after: goesOut},
		"create with an unknown one":      {prior: null, planned: row(tftypes.UnknownValue), fails: true, during: goesOut, after: goesOut},
		"update":                          {prior: row(uid), planned: row(uid), fails: true, during: goesOut, after: goesOut},
		"delete":                          {prior: row(uid), planned: null, fails: true, during: goesOut, after: goesOut},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var marks takeovers
			meta := &Meta{takeovers: &marks, failedCreates: failedCreates{}}
			fate := func() deleteFate {
				done, got := marks.startDelete(deletedObject{uid: uid}, "", meta.failedCreates)
				done(got)
				return got
			}
			server := &adoptingServer{}
			if tc.fails {
				server.diags = []*tfprotov6.Diagnostic{{Severity: tfprotov6.DiagnosticSeverityError, Summary: "no"}}
			}
			server.during = func(ctx context.Context) {
				if got := fate(); got != tc.during {
					t.Errorf("a delete during the call is %d, want %d", got, tc.during)
				}
				if tc.settles {
					takesNothing(ctx)
				}
			}
			wrapped, ok := WrapProtocolServer(server).(*registeringServer)
			if !ok {
				t.Fatal("the server isn't wrapped")
			}
			registerCreatesOf(wrapped.creates.context(t.Context()), meta)
			prior, planned := dynamic(t, adoptingObject, tc.prior), dynamic(t, adoptingObject, tc.planned)
			if _, err := wrapped.ApplyResourceChange(t.Context(), &tfprotov6.ApplyResourceChangeRequest{TypeName: adoptingType, PriorState: prior, PlannedState: planned}); err != nil {
				t.Fatal(err)
			}
			if got := fate(); got != tc.after {
				t.Errorf("a delete after the call is %d, want %d", got, tc.after)
			}
		})
	}
}

// Without this the server registers no create, and deletes don't wait for one.
func TestConfiguringTheProviderStartsTheCreateRegistry(t *testing.T) {
	t.Parallel()
	server, _ := deprecationHeaderProtocol(t, "http://127.0.0.1", "id", "secret")
	wrapped, ok := server.(*registeringServer)
	if !ok {
		t.Fatal("the server isn't wrapped")
	}
	if meta := wrapped.creates.configured(); meta == nil || meta.takeovers == nil {
		t.Error("the registry doesn't follow the configured provider")
	}
}

func dynamic(t *testing.T, at tftypes.Type, v tftypes.Value) *tfprotov6.DynamicValue {
	t.Helper()
	d, err := tfprotov6.NewDynamicValue(at, v)
	if err != nil {
		t.Fatal(err)
	}
	return &d
}

// Every resource whose create can take an object over runs in the tests that
// start a delete at each of its requests. Those fail for a create that registers
// too late, so a new resource has to be in their list.
func TestEveryTakeoverIsTested(t *testing.T) {
	t.Parallel()
	tested, kinds := map[string]bool{}, worldKinds("p", "one")
	for kind := range takenOverKinds {
		tested[ResourceName(kinds[kind].suffix)] = true
	}
	schemas, err := providerserver.NewProtocol6(New("test")())().GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for name, schema := range schemas.ResourceSchemas {
		takes := slices.ContainsFunc(schema.Block.Attributes, func(a *tfprotov6.SchemaAttribute) bool {
			return a.Name == createTokenAttribute || a.Name == adoptUIDAttribute
		})
		if takes != tested[name] {
			t.Errorf("%s can take an object over: %t, but takenOverKinds has it: %t", name, takes, tested[name])
		}
	}
}

// Objects of one ID under two parents have two places, so the create of one
// doesn't hold up the delete of the other.
func TestThePlaceNamesTheParent(t *testing.T) {
	t.Parallel()
	target := clusterTarget{region: "r", project: "p"}
	under := func(parent string) readsAttribute {
		return func(_ context.Context, at path.Path, v any) (ds diag.Diagnostics) {
			if got, ok := v.(*types.String); ok && (at.Equal(path.Root(nameNetwork)) || at.Equal(path.Root("vpc"))) {
				*got = types.StringValue(parent)
				return nil
			}
			ds.AddError("unexpected read", at.String())
			return ds
		}
	}
	var ds diag.Diagnostics
	subnets := (&subnetResource{}).ops()
	peerings := (&vpcPeeringResource{}).ops()
	for name, place := range map[string]func(parent string) string{
		"subnet": func(parent string) string {
			return subnets.placeIn(t.Context(), target, subnetModel{ID: types.StringValue("one")}, under(parent), &ds)
		},
		"VPC peering": func(parent string) string {
			return peerings.placeIn(t.Context(), target, vpcPeeringModel{ID: types.StringValue("one")}, under(parent), &ds)
		},
	} {
		if one, same, other := place("a"), place("a"), place("b"); one != same || one == other {
			t.Errorf("%s: one ID is at %q and %q under one parent, and at %q under another", name, one, same, other)
		}
	}
	if ds.HasError() {
		t.Fatal(ds)
	}
}
