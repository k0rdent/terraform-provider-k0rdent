package provider

import (
	"bytes"
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// legacyServer is a provider with one network, whose reads the test answers.
type legacyServer struct {
	tfprotov6.ProviderServer
	t       *testing.T
	reads   int
	asked   *tfprotov6.ReadResourceRequest
	applied *tfprotov6.ApplyResourceChangeRequest
	answer  func(context.Context, *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error)
}

var legacyNetworkNames = []string{"id", nameRegion, nameProject, nameNetwork, "uid", nameState, "type", "evpn", "infiniband", "nvlink", "vpc", nameClusterID}

func legacyNetworkType() tftypes.Object {
	types := map[string]tftypes.Type{}
	for _, name := range legacyNetworkNames {
		types[name] = tftypes.String
	}
	return tftypes.Object{AttributeTypes: types}
}

func legacyNetwork(t *testing.T, id, uid string) *tfprotov6.DynamicValue {
	t.Helper()
	values := rowValues{}
	for _, name := range legacyNetworkNames {
		values[name] = tftypes.NewValue(tftypes.String, nil)
	}
	values["id"] = str(id)
	if uid != "" {
		values["uid"] = str(uid)
	}
	out, err := tfprotov6.NewDynamicValue(legacyNetworkType(), tftypes.NewValue(legacyNetworkType(), values))
	if err != nil {
		t.Fatal(err)
	}
	return &out
}

func legacyUIDOf(t *testing.T, state *tfprotov6.DynamicValue) string {
	t.Helper()
	value, err := state.Unmarshal(legacyNetworkType())
	row := legacyRow{}
	if err != nil || value.As(&row.values) != nil {
		t.Fatal("the state can't be read")
	}
	return row.text("uid")
}

func (s *legacyServer) GetProviderSchema(context.Context, *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	block := &tfprotov6.SchemaBlock{}
	for _, name := range legacyNetworkNames {
		block.Attributes = append(block.Attributes, &tfprotov6.SchemaAttribute{Name: name, Type: tftypes.String, Computed: true})
	}
	return &tfprotov6.GetProviderSchemaResponse{ResourceSchemas: map[string]*tfprotov6.Schema{ResourceName(networkResourceSuffix): {Block: block}}}, nil
}

func (s *legacyServer) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	s.reads, s.asked = s.reads+1, req
	return s.answer(ctx, req)
}

func (s *legacyServer) PlanResourceChange(_ context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	return &tfprotov6.PlanResourceChangeResponse{PlannedState: req.ProposedNewState, PlannedPrivate: req.PriorPrivate}, nil
}

func (s *legacyServer) ApplyResourceChange(_ context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	s.applied = req
	return &tfprotov6.ApplyResourceChangeResponse{NewState: req.PlannedState, Private: req.PlannedPrivate}, nil
}

// live answers every read with an object that has uid.
func (s *legacyServer) live(uid string) *legacyServer {
	s.answer = func(ctx context.Context, _ *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		if seen, ok := ctx.Value(legacyAnswerKey{}).(*legacyAnswer); ok {
			seen.observe("n", []byte(`{"id": "n"}`))
		}
		return &tfprotov6.ReadResourceResponse{NewState: legacyNetwork(s.t, "n", uid)}, nil
	}
	return s
}

func noNetwork(t *testing.T) *tfprotov6.DynamicValue {
	t.Helper()
	none, err := tfprotov6.NewDynamicValue(legacyNetworkType(), tftypes.NewValue(legacyNetworkType(), nil))
	if err != nil {
		t.Fatal(err)
	}
	return &none
}

func (s *legacyServer) delete(l *legacyRows, private []byte) *tfprotov6.ApplyResourceChangeResponse {
	s.t.Helper()
	s.applied = nil
	resp, err := l.apply(s.t.Context(), s, &tfprotov6.ApplyResourceChangeRequest{TypeName: ResourceName(networkResourceSuffix),
		PriorState: legacyNetwork(s.t, "n", ""), PlannedState: noNetwork(s.t), PlannedPrivate: private})
	if err != nil {
		s.t.Fatal(err)
	}
	return resp
}

func (s *legacyServer) planDelete(l *legacyRows, private []byte) []byte {
	s.t.Helper()
	resp, err := l.plan(s.t.Context(), s, &tfprotov6.PlanResourceChangeRequest{TypeName: ResourceName(networkResourceSuffix),
		PriorState: legacyNetwork(s.t, "n", ""), ProposedNewState: noNetwork(s.t), PriorPrivate: private})
	if err != nil {
		s.t.Fatal(err)
	}
	return resp.PlannedPrivate
}

// A healthy row's UID is in private data, so nothing extra is read or said.
func TestLegacyHealthyRowIsLeftAsItIs(t *testing.T) {
	s, l := (&legacyServer{t: t}).live("theirs"), &legacyRows{}
	private := legacyUID(t, "ours")
	req := &tfprotov6.ReadResourceRequest{TypeName: ResourceName(networkResourceSuffix), CurrentState: legacyNetwork(t, "n", ""), Private: private}
	resp, err := l.read(t.Context(), s, req)
	if err != nil || len(resp.Diagnostics) != 0 || legacyUIDOf(t, resp.NewState) != "theirs" || s.reads != 1 || s.asked.CurrentState != req.CurrentState || !bytes.Equal(s.asked.Private, private) {
		t.Errorf("the refresh changed: %d reads, %v, %v", s.reads, resp, err)
	}
	if planned := s.planDelete(l, private); !bytes.Equal(planned, private) {
		t.Errorf("the destroy's plan changed private data to %s", planned)
	}
	if s.delete(l, private); s.applied == nil || !bytes.Equal(s.applied.PlannedPrivate, private) || s.reads != 1 {
		t.Error("the delete changed")
	}
}

// Core gives the delete of a tainted row no private data at all.
func TestLegacyDeleteNeedsTheMarkOfItsPlan(t *testing.T) {
	s, l := (&legacyServer{t: t}).live("u"), &legacyRows{}
	if resp := s.delete(l, nil); s.applied != nil || s.reads != 0 || resp.NewState != nil || !protocolFailed(resp.Diagnostics) {
		t.Errorf("a delete without a mark gave %+v", resp)
	}
	resp := s.delete(l, s.planDelete(l, nil))
	if s.applied == nil || protocolFailed(resp.Diagnostics) || legacyUIDOf(t, s.applied.PriorState) != "u" || heldUID(t.Context(), rawPrivate(s.applied.PlannedPrivate)) != "u" {
		t.Errorf("a planned delete gave %+v", resp)
	}
}

func TestLegacyDeleteOfAnObjectThatIsGone(t *testing.T) {
	s, l := &legacyServer{t: t}, &legacyRows{}
	s.answer = func(context.Context, *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		return &tfprotov6.ReadResourceResponse{NewState: noNetwork(t)}, nil
	}
	if resp := s.delete(l, s.planDelete(l, nil)); protocolFailed(resp.Diagnostics) || resp.NewState == nil || s.applied != nil {
		t.Errorf("the delete gave %+v", resp)
	}
}

// This version can save a create that got no UID. It mustn't pass for v0.1.0's.
func TestLegacyCreateWithoutAUIDIsMarked(t *testing.T) {
	s, l := (&legacyServer{t: t}).live("u"), &legacyRows{}
	for uid, marked := range map[string]bool{"": true, "u": false} {
		resp, err := l.apply(t.Context(), s, &tfprotov6.ApplyResourceChangeRequest{TypeName: ResourceName(networkResourceSuffix),
			PriorState: noNetwork(t), PlannedState: legacyNetwork(t, "n", uid)})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := createdWithoutUIDKey.get(t.Context(), rawPrivate(resp.Private)); got != marked {
			t.Errorf("a create with UID %q is marked = %v, want %v", uid, got, marked)
		}
	}
}

// TestLegacyReadPassesOnThePlatformsError checks that the caller sees the
// platform error that prevented verification of the row.
func TestLegacyReadPassesOnThePlatformsError(t *testing.T) {
	refused := &tfprotov6.Diagnostic{Severity: tfprotov6.DiagnosticSeverityError, Summary: "HTTP 403"}
	s, l := &legacyServer{t: t}, &legacyRows{}
	s.answer = func(_ context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		return &tfprotov6.ReadResourceResponse{NewState: req.CurrentState, Diagnostics: []*tfprotov6.Diagnostic{refused}}, nil
	}
	resp, err := l.read(t.Context(), s, &tfprotov6.ReadResourceRequest{TypeName: ResourceName(networkResourceSuffix), CurrentState: legacyNetwork(t, "n", "")})
	if err != nil || len(resp.Diagnostics) != 1 || resp.Diagnostics[0] != refused {
		t.Errorf("the refresh says %v %v", resp, err)
	}
	s.answer = func(context.Context, *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		return &tfprotov6.ReadResourceResponse{Diagnostics: []*tfprotov6.Diagnostic{refused}}, nil
	}
	if got := s.delete(l, s.planDelete(l, nil)); len(got.Diagnostics) != 1 || got.Diagnostics[0] != refused || got.NewState != nil || s.applied != nil {
		t.Errorf("the delete gave %+v", got)
	}
}

// A refresh leaves a replaced cluster's row as it was. The delete of a tainted
// one sees only the row, so the recorded UID has to be in it.
func TestLegacyRefreshKeepsTheRecordedUIDInTheRow(t *testing.T) {
	s, l := &legacyServer{t: t}, &legacyRows{}
	s.answer = func(_ context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		return &tfprotov6.ReadResourceResponse{NewState: req.CurrentState}, nil
	}
	for private, want := range map[string]string{"ours": "ours", "": ""} {
		req := &tfprotov6.ReadResourceRequest{TypeName: ResourceName(networkResourceSuffix), CurrentState: legacyNetwork(t, "n", ""), Private: legacyUID(t, private)}
		if private == "" {
			req.Private = mustPrivate(t, createdWithoutUIDKey.name)
		}
		resp, err := l.read(t.Context(), s, req)
		if err != nil || legacyUIDOf(t, resp.NewState) != want {
			t.Errorf("the row holds %v, want UID %q: %v", resp, want, err)
		}
	}
}

func mustPrivate(t *testing.T, key string) []byte {
	t.Helper()
	private, err := setPrivateKey(nil, key)
	if err != nil {
		t.Fatal(err)
	}
	return private
}

// TestLegacyUpdateFillsInOnlyAnUnknownUID checks that apply supplies the UID
// only when the plan leaves it unknown.
func TestLegacyUpdateFillsInOnlyAnUnknownUID(t *testing.T) {
	s, l := (&legacyServer{t: t}).live("u"), &legacyRows{}
	update := func(planned *tfprotov6.DynamicValue) *tfprotov6.ApplyResourceChangeResponse {
		t.Helper()
		s.applied = nil
		resp, err := l.apply(t.Context(), s, &tfprotov6.ApplyResourceChangeRequest{TypeName: ResourceName(networkResourceSuffix),
			PriorState: legacyNetwork(t, "n", ""), PlannedState: planned})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if update(legacyNetwork(t, "n", "")); s.applied == nil || legacyUIDOf(t, s.applied.PriorState) != "" || s.reads != 0 {
		t.Error("a plan without a UID was given one")
	}
	row := legacyRow{}
	value, err := legacyNetwork(t, "n", "").Unmarshal(legacyNetworkType())
	if err != nil || value.As(&row.values) != nil {
		t.Fatal(err)
	}
	row.values["uid"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	unknown, err := tfprotov6.NewDynamicValue(legacyNetworkType(), tftypes.NewValue(legacyNetworkType(), row.values))
	if err != nil {
		t.Fatal(err)
	}
	if update(&unknown); s.applied == nil || legacyUIDOf(t, s.applied.PriorState) != "u" {
		t.Error("an unknown UID wasn't filled in")
	}
	s.answer = func(context.Context, *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
		return &tfprotov6.ReadResourceResponse{NewState: noNetwork(t)}, nil
	}
	if resp := update(&unknown); !protocolFailed(resp.Diagnostics) || resp.NewState != nil || s.applied != nil {
		t.Errorf("an update of an object that's gone gave %+v", resp)
	}
}

func TestLegacyWarningIsGivenOnce(t *testing.T) {
	l, row := &legacyRows{}, legacyRow{suffix: networkResourceSuffix, values: rowValues{"id": str("n")}}
	var said []*tfprotov6.Diagnostic
	for _, uid := range []string{"u", "u", "v"} {
		l.warn(&said, row, uid, nil)
	}
	if len(said) != 2 {
		t.Errorf("%d warnings for two objects", len(said))
	}
}

// Two projects, or two kinds, can hold objects with one ID.
func TestLegacyRowsWithOneIDEachWarn(t *testing.T) {
	l := &legacyRows{}
	for _, row := range []legacyRow{
		{suffix: networkResourceSuffix, values: rowValues{"id": str("n"), "project": str("a")}},
		{suffix: networkResourceSuffix, values: rowValues{"id": str("n"), "project": str("b")}},
		{suffix: subnetResourceSuffix, values: rowValues{"id": str("n"), "project": str("a")}},
		{suffix: subnetResourceSuffix, values: rowValues{"id": str("n"), "project": str("a"), "network": str("one")}},
		{suffix: subnetResourceSuffix, values: rowValues{"id": str("n"), "project": str("a"), "network": str("two")}},
		{suffix: vpcPeeringResourceSuffix, values: rowValues{"id": str("n"), "project": str("a"), "vpc": str("one")}},
		{suffix: vpcPeeringResourceSuffix, values: rowValues{"id": str("n"), "project": str("a"), "vpc": str("two")}},
		{suffix: projectResourceSuffix, values: rowValues{"id": str("n"), "organization_id": str("one")}},
		{suffix: projectResourceSuffix, values: rowValues{"id": str("n"), "organization_id": str("two")}},
	} {
		if !l.once(row.warningKey()) || l.once(row.warningKey()) {
			t.Errorf("want one warning for %s", row.warningKey())
		}
	}
}

func unknownUID(t *testing.T) *tfprotov6.DynamicValue {
	t.Helper()
	row := legacyRow{}
	value, err := legacyNetwork(t, "n", "").Unmarshal(legacyNetworkType())
	if err != nil || value.As(&row.values) != nil {
		t.Fatal(err)
	}
	row.values["uid"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	out, err := tfprotov6.NewDynamicValue(legacyNetworkType(), tftypes.NewValue(legacyNetworkType(), row.values))
	if err != nil {
		t.Fatal(err)
	}
	return &out
}

// An update's plan warns only when it changes the row, unless the refresh
// already said why the row was refused. Only a destroy's plan leaves the mark.
func TestLegacyUpdatePlanWarnsOfAnUncheckedRow(t *testing.T) {
	s := (&legacyServer{t: t}).live("")
	plan := func(l *legacyRows, next *tfprotov6.DynamicValue) *tfprotov6.PlanResourceChangeResponse {
		t.Helper()
		resp, err := l.plan(t.Context(), s, &tfprotov6.PlanResourceChangeRequest{TypeName: ResourceName(networkResourceSuffix),
			PriorState: legacyNetwork(t, "n", ""), ProposedNewState: next})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if resp := plan(&legacyRows{}, legacyNetwork(t, "n", "")); len(resp.Diagnostics) != 0 {
		t.Errorf("a plan without changes says %q", resp.Diagnostics[0].Summary)
	}
	resp := plan(&legacyRows{}, unknownUID(t))
	if marked, _ := noUIDKey.get(t.Context(), rawPrivate(resp.PlannedPrivate)); len(resp.Diagnostics) != 1 || marked {
		t.Errorf("an update's plan gave %d warnings and the destroy's mark = %v", len(resp.Diagnostics), marked)
	}
	refused := &legacyRows{}
	read, err := refused.read(t.Context(), s, &tfprotov6.ReadResourceRequest{TypeName: ResourceName(networkResourceSuffix), CurrentState: legacyNetwork(t, "n", "")})
	if err != nil || len(read.Diagnostics) != 1 {
		t.Fatalf("the refresh gave %v %v", read, err)
	}
	if resp := plan(refused, unknownUID(t)); len(resp.Diagnostics) != 0 {
		t.Errorf("the plan repeats the refresh: %q", resp.Diagnostics[0].Summary)
	}
}
