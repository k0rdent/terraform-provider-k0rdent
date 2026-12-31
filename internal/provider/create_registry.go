package provider

import (
	"context"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// createRegistry registers every create that names its object in `adopt_uid`
// before the resource plans or applies it. A create that finds its object by
// ID adds the place itself, in lookFor.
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

// WrapCLIProtocolServer lets plugin processes started by the same CLI report
// plan conflicts that cross aliases. Debug servers lack that parent.
func WrapCLIProtocolServer(server tfprotov6.ProviderServer, debug bool) tfprotov6.ProviderServer {
	wrapped := WrapProtocolServer(server)
	if registering, ok := wrapped.(*registeringServer); ok {
		registering.shareAliasPlans = !debug
		registering.standalonePlan = !debug && parentRunsPlan()
	}
	return wrapped
}

// registeringServer is the outermost layer of the provider's protocol server.
type registeringServer struct {
	*redactingProtocolServer
	creates         createRegistry
	shareAliasPlans bool
	standalonePlan  bool
}

func (s *registeringServer) ConfigureProvider(ctx context.Context, req *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	return s.redactingProtocolServer.ConfigureProvider(s.creates.context(ctx), req)
}

func (s *registeringServer) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	if s.shareAliasPlans {
		ctx = context.WithValue(ctx, aliasResourceKindKey{}, strings.TrimPrefix(req.TypeName, ResourcePrefix()))
	}
	return s.redactingProtocolServer.ReadResource(ctx, req)
}

func (s *registeringServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	meta := s.creates.configured()
	if s.shareAliasPlans {
		ctx = context.WithValue(ctx, aliasApplyKey{}, meta)
		ctx = context.WithValue(ctx, aliasResourceKindKey{}, strings.TrimPrefix(req.TypeName, ResourcePrefix()))
		if pid, ok := aliasCreatorKey.get(ctx, rawPrivate(req.PlannedPrivate)); ok {
			ctx = context.WithValue(ctx, aliasCreatorContextKey{}, pid)
			apply := *req
			apply.PlannedPrivate = withoutPrivateKeys(req.PlannedPrivate, aliasCreatorKey.name)
			req = &apply
		}
	}
	var looks *search
	if isNull(req.PriorState) && !isNull(req.PlannedState) {
		s.creates.made(req.TypeName)
		looks = s.creates.watch(ctx, s.server, req.TypeName, req.PlannedState)
		if looks != nil {
			ctx = withSearch(ctx, looks)
		}
	}
	resp, err := completeAliasMove(ctx, meta, s.redactingProtocolServer, req)
	looks.finish(resp == nil || hasProtocolError(resp.Diagnostics))
	return resp, err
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

// watch registers a create for as long as this call can refuse it.
func (c *createRegistry) watch(ctx context.Context, server tfprotov6.ProviderServer, kind string, values *tfprotov6.DynamicValue) *search {
	meta := c.configured()
	if meta == nil || meta.takeovers == nil || isNull(values) {
		return nil
	}
	uid := c.adoptedUID(ctx, server, kind, values)
	if uid == "" {
		return nil
	}
	looks := meta.takeovers.lookForUID(uid)
	looks.failed = meta.failedCreates
	return looks
}

func (s *search) finish(refused bool) {
	if s != nil && refused {
		s.fail(s.failed)
		return
	}
	s.end()
}

func (c *createRegistry) made(typeName string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.creates != nil {
		c.creates[typeName] = true
	}
}

// adoptedUID is the known `adopt_uid` in the create's configuration or plan.
func (c *createRegistry) adoptedUID(ctx context.Context, server tfprotov6.ProviderServer, kind string, raw *tfprotov6.DynamicValue) string {
	at := c.resourceType(ctx, server, kind)
	if at == nil {
		return ""
	}
	planned, err := raw.Unmarshal(at)
	if err != nil {
		return "" // The framework can't read the plan either, and refuses it.
	}
	var values map[string]tftypes.Value
	var uid *string
	if planned.As(&values) != nil {
		return ""
	}
	if value, has := values[adoptUIDAttribute]; !has || !value.IsKnown() || value.As(&uid) != nil {
		return ""
	}
	return deref(uid)
}

func (c *createRegistry) resourceType(ctx context.Context, server tfprotov6.ProviderServer, kind string) tftypes.Type {
	c.once.Do(func() { c.types = resourceTypes(context.WithoutCancel(ctx), server) })
	return c.types[kind]
}

func resourceTypes(ctx context.Context, server tfprotov6.ProviderServer) map[string]tftypes.Type {
	types := map[string]tftypes.Type{}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil || schemas == nil {
		return types
	}
	for name, schema := range schemas.ResourceSchemas {
		if object, ok := schema.ValueType().(tftypes.Object); ok {
			types[name] = object
		}
	}
	return types
}
