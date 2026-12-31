package provider

import (
	"context"
	"sync"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// createRegistry registers every create that names its object in `adopt_uid`
// before the resource's own code runs, so no resource can leave that out. A
// create that finds its object by ID adds the place itself, in lookFor.
type createRegistry struct {
	once  sync.Once
	types map[string]tftypes.Type

	mu   sync.Mutex
	meta *Meta
	// creates has the resource types that this apply made an object of.
	creates map[string]bool
}

// WrapProtocolServer is the final boundary for provider diagnostics, and
// registers creates.
func WrapProtocolServer(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	if wrapped, ok := server.(*registeringServer); ok {
		return wrapped
	}
	return &registeringServer{redactingProtocolServer: &redactingProtocolServer{server: server}}
}

// registeringServer is the outermost layer of the provider's protocol server.
type registeringServer struct {
	*redactingProtocolServer
	creates createRegistry
}

func (s *registeringServer) ConfigureProvider(ctx context.Context, req *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	return s.redactingProtocolServer.ConfigureProvider(s.creates.context(ctx), req)
}

func (s *registeringServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	ctx, done := s.creates.start(ctx, s.server, req)
	resp, err := s.redactingProtocolServer.ApplyResourceChange(ctx, req)
	done(resp)
	return resp, err
}

func (s *registeringServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	return s.redactingProtocolServer.PlanResourceChange(s.creates.planning(ctx, req.TypeName), req)
}

// planning marks the plan of a resource type that this apply made an object of.
// Terraform plans the delete of a deposed copy again after the create that
// replaces it.
func (c *createRegistry) planning(ctx context.Context, typeName string) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.creates[typeName] {
		return ctx
	}
	return replacing(ctx)
}

type createRegistryKey struct{}

func (c *createRegistry) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, createRegistryKey{}, c)
}

// registerCreatesOf makes the registry of this protocol server, if it has one,
// follow a newly configured provider.
func registerCreatesOf(ctx context.Context, meta *Meta) {
	if c, ok := ctx.Value(createRegistryKey{}).(*createRegistry); ok {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.meta, c.creates = meta, map[string]bool{}
	}
}

func (c *createRegistry) configured() *Meta {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.meta
}

// start registers the create in req. The function it returns ends the search,
// unless the create has already settled it.
func (c *createRegistry) start(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest) (context.Context, func(*tfprotov6.ApplyResourceChangeResponse)) {
	if isNull(req.PriorState) && !isNull(req.PlannedState) {
		c.made(req.TypeName)
	}
	meta := c.configured()
	uid := ""
	if meta != nil && meta.takeovers != nil {
		uid = c.adoptedUID(ctx, server, req)
	}
	if uid == "" {
		return ctx, func(*tfprotov6.ApplyResourceChangeResponse) {
			// This create names no object by UID.
		}
	}
	looks := meta.takeovers.lookForUID(uid)
	looks.failed = meta.failedCreates
	return withSearch(ctx, looks), func(resp *tfprotov6.ApplyResourceChangeResponse) {
		if resp == nil || hasProtocolError(resp.Diagnostics) {
			looks.fail(meta.failedCreates)
			return
		}
		looks.end()
	}
}

func (c *createRegistry) made(typeName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.creates != nil {
		c.creates[typeName] = true
	}
}

// adoptedUID is the `adopt_uid` of a planned create, or "".
func (c *createRegistry) adoptedUID(ctx context.Context, server tfprotov6.ProviderServer, req *tfprotov6.ApplyResourceChangeRequest) string {
	if !isNull(req.PriorState) || isNull(req.PlannedState) {
		return ""
	}
	c.once.Do(func() { c.types = adoptingTypes(context.WithoutCancel(ctx), server) })
	at, adopts := c.types[req.TypeName]
	if !adopts {
		return ""
	}
	planned, err := req.PlannedState.Unmarshal(at)
	if err != nil {
		return "" // The framework can't read the plan either, and refuses it.
	}
	var values map[string]tftypes.Value
	var uid *string
	if planned.As(&values) != nil || !values[adoptUIDAttribute].IsKnown() || values[adoptUIDAttribute].As(&uid) != nil {
		return ""
	}
	return deref(uid)
}

// adoptingTypes has the type of every resource with an `adopt_uid`.
func adoptingTypes(ctx context.Context, server tfprotov6.ProviderServer) map[string]tftypes.Type {
	types := map[string]tftypes.Type{}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil || schemas == nil {
		return types
	}
	for name, schema := range schemas.ResourceSchemas {
		if object, ok := schema.ValueType().(tftypes.Object); ok && object.AttributeTypes[adoptUIDAttribute] != nil {
			types[name] = object
		}
	}
	return types
}

func isNull(v *tfprotov6.DynamicValue) bool {
	if v == nil {
		return true
	}
	null, err := v.IsNull()
	return err == nil && null
}

func hasProtocolError(diags []*tfprotov6.Diagnostic) bool {
	for _, d := range diags {
		if d != nil && d.Severity == tfprotov6.DiagnosticSeverityError {
			return true
		}
	}
	return false
}
