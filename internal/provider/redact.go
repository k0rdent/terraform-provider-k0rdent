package provider

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// WrapProtocolServer is the final boundary for provider diagnostics.
// It redacts and escapes diagnostics after the underlying RPC returns.
func WrapProtocolServer(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	if wrapped, ok := server.(*redactingProtocolServer); ok {
		return wrapped
	}
	return &redactingProtocolServer{server: server}
}

type redactingProtocolServer struct {
	server       tfprotov6.ProviderServer
	deprecations platformDeprecations
	relays       relayRegistry

	stopMu          sync.Mutex
	stopped         bool
	readPlanCancels map[context.Context]context.CancelCauseFunc
}

const interruptedRunReason = "the run was interrupted"

var errProviderStopped = fmt.Errorf("%s: %w", interruptedRunReason, context.Canceled)

func redactProtocolDiagnostics(diagnostics []*tfprotov6.Diagnostic) {
	for _, d := range diagnostics {
		if d == nil {
			continue
		}
		hideSSHKeys(d)
		d.Summary = escapeControl(k0rdent.RedactDiagnosticText(d.Summary))
		d.Detail = escapeControl(k0rdent.RedactDiagnosticText(d.Detail))
	}
}

func (s *redactingProtocolServer) platformDiagnostics(diags []*tfprotov6.Diagnostic) []*tfprotov6.Diagnostic {
	diags = append(diags, s.deprecations.warnings()...)
	redactProtocolDiagnostics(diags)
	return diags
}

func (s *redactingProtocolServer) readPlanDiagnostics(ctx context.Context, diags []*tfprotov6.Diagnostic) []*tfprotov6.Diagnostic {
	if context.Cause(ctx) == errProviderStopped {
		// A request stopped before token minting can report plain cancellation.
		for _, d := range diags {
			if d != nil && d.Severity == tfprotov6.DiagnosticSeverityError &&
				strings.Contains(d.Detail, context.Canceled.Error()) && !strings.Contains(d.Summary, interruptedRunReason) {
				d.Summary += " because " + interruptedRunReason
			}
		}
	}
	return s.platformDiagnostics(diags)
}

func (s *redactingProtocolServer) GetMetadata(ctx context.Context, req *tfprotov6.GetMetadataRequest) (*tfprotov6.GetMetadataResponse, error) {
	resp, err := s.server.GetMetadata(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) GetProviderSchema(ctx context.Context, req *tfprotov6.GetProviderSchemaRequest) (*tfprotov6.GetProviderSchemaResponse, error) {
	resp, err := s.server.GetProviderSchema(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) GetResourceIdentitySchemas(ctx context.Context, req *tfprotov6.GetResourceIdentitySchemasRequest) (*tfprotov6.GetResourceIdentitySchemasResponse, error) {
	resp, err := s.server.GetResourceIdentitySchemas(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ValidateProviderConfig(ctx context.Context, req *tfprotov6.ValidateProviderConfigRequest) (*tfprotov6.ValidateProviderConfigResponse, error) {
	resp, err := s.server.ValidateProviderConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ConfigureProvider(ctx context.Context, req *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	resp, err := s.server.ConfigureProvider(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) StopProvider(ctx context.Context, req *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error) {
	s.stopMu.Lock()
	s.stopped = true
	for _, cancel := range s.readPlanCancels {
		cancel(errProviderStopped)
	}
	s.readPlanCancels = nil
	s.stopMu.Unlock()

	resp, err := s.server.StopProvider(ctx, req)
	// Relays stay open: Terraform sends StopProvider at the first interrupt, lets
	// running operations finish, then closes each ephemeral resource.
	// StopProvider has no diagnostic channel. Report leftover notices through
	// the provider logger and preserve the protocol's shutdown result.
	for _, warning := range s.platformDiagnostics(nil) {
		tflog.Warn(ctx, warning.Summary, map[string]any{"detail": warning.Detail})
	}
	return resp, err
}

// The framework cancels only the contexts it has already registered. Check
// for stop and register the read or plan under the same lock so it cannot
// miss the interrupt, even if it enters the framework after StopProvider.
func (s *redactingProtocolServer) readPlanContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	if s.stopped {
		cancel(errProviderStopped)
		return ctx, func() { cancel(nil) }
	}
	if s.readPlanCancels == nil {
		s.readPlanCancels = make(map[context.Context]context.CancelCauseFunc)
	}
	s.readPlanCancels[ctx] = cancel
	return ctx, func() {
		cancel(nil)
		s.stopMu.Lock()
		delete(s.readPlanCancels, ctx)
		s.stopMu.Unlock()
	}
}

func (s *redactingProtocolServer) ValidateResourceConfig(ctx context.Context, req *tfprotov6.ValidateResourceConfigRequest) (*tfprotov6.ValidateResourceConfigResponse, error) {
	resp, err := s.server.ValidateResourceConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) UpgradeResourceState(ctx context.Context, req *tfprotov6.UpgradeResourceStateRequest) (*tfprotov6.UpgradeResourceStateResponse, error) {
	resp, err := s.server.UpgradeResourceState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	ctx, done := s.readPlanContext(ctx)
	defer done()
	resp, err := s.server.ReadResource(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.readPlanDiagnostics(ctx, resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	ctx, done := s.readPlanContext(ctx)
	defer done()
	resp, err := s.server.PlanResourceChange(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.readPlanDiagnostics(ctx, resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resp, err := s.server.ApplyResourceChange(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ImportResourceState(ctx context.Context, req *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	resp, err := s.server.ImportResourceState(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) MoveResourceState(ctx context.Context, req *tfprotov6.MoveResourceStateRequest) (*tfprotov6.MoveResourceStateResponse, error) {
	resp, err := s.server.MoveResourceState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) UpgradeResourceIdentity(ctx context.Context, req *tfprotov6.UpgradeResourceIdentityRequest) (*tfprotov6.UpgradeResourceIdentityResponse, error) {
	resp, err := s.server.UpgradeResourceIdentity(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) GenerateResourceConfig(ctx context.Context, req *tfprotov6.GenerateResourceConfigRequest) (*tfprotov6.GenerateResourceConfigResponse, error) {
	resp, err := s.server.GenerateResourceConfig(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ValidateDataResourceConfig(ctx context.Context, req *tfprotov6.ValidateDataResourceConfigRequest) (*tfprotov6.ValidateDataResourceConfigResponse, error) {
	resp, err := s.server.ValidateDataResourceConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ReadDataSource(ctx context.Context, req *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error) {
	ctx, done := s.readPlanContext(ctx)
	defer done()
	resp, err := s.server.ReadDataSource(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.readPlanDiagnostics(ctx, resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) CallFunction(ctx context.Context, req *tfprotov6.CallFunctionRequest) (*tfprotov6.CallFunctionResponse, error) {
	return s.server.CallFunction(ctx, req)
}

func (s *redactingProtocolServer) GetFunctions(ctx context.Context, req *tfprotov6.GetFunctionsRequest) (*tfprotov6.GetFunctionsResponse, error) {
	resp, err := s.server.GetFunctions(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ValidateEphemeralResourceConfig(ctx context.Context, req *tfprotov6.ValidateEphemeralResourceConfigRequest) (*tfprotov6.ValidateEphemeralResourceConfigResponse, error) {
	resp, err := s.server.ValidateEphemeralResourceConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) OpenEphemeralResource(ctx context.Context, req *tfprotov6.OpenEphemeralResourceRequest) (*tfprotov6.OpenEphemeralResourceResponse, error) {
	resp, err := s.server.OpenEphemeralResource(s.relays.context(s.deprecations.context(ctx)), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) RenewEphemeralResource(ctx context.Context, req *tfprotov6.RenewEphemeralResourceRequest) (*tfprotov6.RenewEphemeralResourceResponse, error) {
	resp, err := s.server.RenewEphemeralResource(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) CloseEphemeralResource(ctx context.Context, req *tfprotov6.CloseEphemeralResourceRequest) (*tfprotov6.CloseEphemeralResourceResponse, error) {
	resp, err := s.server.CloseEphemeralResource(s.relays.context(s.deprecations.context(ctx)), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}
