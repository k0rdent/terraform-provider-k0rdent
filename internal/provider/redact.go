package provider

import (
	"context"
	"fmt"
	"os"
	"unicode"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Match raw and trimmed credentials before escaping controls. See ADR 7.
func redactDiagnosticText(text string) string {
	return escapeControl(redactDiagnosticCredentials(text))
}

func redactDiagnosticCredentials(text string) string {
	for _, name := range []string{EnvVar(envClientSecret), EnvVar(envAPIKey)} {
		k0rdent.RegisterDiagnosticSecret(os.Getenv(name))
	}
	return k0rdent.RedactDiagnosticText(text)
}

func escapeControl(text string) string {
	return k0rdent.EscapeDiagnosticControl(text)
}

func isEscapedControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}

// WrapProtocolServer is the final boundary for provider diagnostics.
// It redacts and escapes diagnostics after the underlying RPC returns.
func WrapProtocolServer(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
	if wrapped, ok := server.(*redactingProtocolServer); ok {
		return wrapped
	}
	return &redactingProtocolServer{server: server}
}

type redactingProtocolServer struct {
	server tfprotov6.ProviderServer
}

func redactProtocolDiagnostics(diagnostics []*tfprotov6.Diagnostic) {
	for _, d := range diagnostics {
		if d == nil {
			continue
		}
		d.Summary = escapeControl(k0rdent.RedactDiagnosticText(d.Summary))
		d.Detail = escapeControl(k0rdent.RedactDiagnosticText(d.Detail))
	}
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
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ConfigureProvider(ctx context.Context, req *tfprotov6.ConfigureProviderRequest) (*tfprotov6.ConfigureProviderResponse, error) {
	resp, err := s.server.ConfigureProvider(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) StopProvider(ctx context.Context, req *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error) {
	return s.server.StopProvider(ctx, req)
}

func (s *redactingProtocolServer) ValidateResourceConfig(ctx context.Context, req *tfprotov6.ValidateResourceConfigRequest) (*tfprotov6.ValidateResourceConfigResponse, error) {
	resp, err := s.server.ValidateResourceConfig(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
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
	resp, err := s.server.ReadResource(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	resp, err := s.server.PlanResourceChange(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resp, err := s.server.ApplyResourceChange(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ImportResourceState(ctx context.Context, req *tfprotov6.ImportResourceStateRequest) (*tfprotov6.ImportResourceStateResponse, error) {
	resp, err := s.server.ImportResourceState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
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
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ReadDataSource(ctx context.Context, req *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error) {
	resp, err := s.server.ReadDataSource(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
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
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) OpenEphemeralResource(ctx context.Context, req *tfprotov6.OpenEphemeralResourceRequest) (*tfprotov6.OpenEphemeralResourceResponse, error) {
	resp, err := s.server.OpenEphemeralResource(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) RenewEphemeralResource(ctx context.Context, req *tfprotov6.RenewEphemeralResourceRequest) (*tfprotov6.RenewEphemeralResourceResponse, error) {
	resp, err := s.server.RenewEphemeralResource(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) CloseEphemeralResource(ctx context.Context, req *tfprotov6.CloseEphemeralResourceRequest) (*tfprotov6.CloseEphemeralResourceResponse, error) {
	resp, err := s.server.CloseEphemeralResource(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ValidateListResourceConfig(ctx context.Context, req *tfprotov6.ValidateListResourceConfigRequest) (*tfprotov6.ValidateListResourceConfigResponse, error) {
	server, err := s.listResourceServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ValidateListResourceConfig(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ListResource(ctx context.Context, req *tfprotov6.ListResourceRequest) (*tfprotov6.ListResourceServerStream, error) {
	server, err := s.listResourceServer()
	if err != nil {
		return nil, err
	}
	stream, err := server.ListResource(ctx, req)
	if stream != nil && stream.Results != nil {
		results := stream.Results
		stream.Results = func(yield func(tfprotov6.ListResourceResult) bool) {
			results(func(result tfprotov6.ListResourceResult) bool {
				redactProtocolDiagnostics(result.Diagnostics)
				return yield(result)
			})
		}
	}
	return stream, err
}

func (s *redactingProtocolServer) listResourceServer() (tfprotov6.ListResourceServer, error) {
	server, ok := s.server.(tfprotov6.ListResourceServer)
	if !ok {
		return nil, fmt.Errorf("the provider server %T doesn't serve list resources", s.server)
	}
	return server, nil
}

func (s *redactingProtocolServer) ValidateActionConfig(ctx context.Context, req *tfprotov6.ValidateActionConfigRequest) (*tfprotov6.ValidateActionConfigResponse, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ValidateActionConfig(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) PlanAction(ctx context.Context, req *tfprotov6.PlanActionRequest) (*tfprotov6.PlanActionResponse, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.PlanAction(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) InvokeAction(ctx context.Context, req *tfprotov6.InvokeActionRequest) (*tfprotov6.InvokeActionServerStream, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	stream, err := server.InvokeAction(ctx, req)
	if stream != nil && stream.Events != nil {
		events := stream.Events
		stream.Events = func(yield func(tfprotov6.InvokeActionEvent) bool) {
			events(func(event tfprotov6.InvokeActionEvent) bool {
				return yield(redactInvokeActionEvent(event))
			})
		}
	}
	return stream, err
}

func redactInvokeActionEvent(event tfprotov6.InvokeActionEvent) tfprotov6.InvokeActionEvent {
	switch typed := event.Type.(type) {
	case tfprotov6.ProgressInvokeActionEventType:
		typed.Message = escapeControl(k0rdent.RedactDiagnosticText(typed.Message))
		event.Type = typed
	case *tfprotov6.ProgressInvokeActionEventType:
		if typed != nil {
			typed.Message = escapeControl(k0rdent.RedactDiagnosticText(typed.Message))
		}
	case tfprotov6.CompletedInvokeActionEventType:
		redactProtocolDiagnostics(typed.Diagnostics)
		event.Type = typed
	case *tfprotov6.CompletedInvokeActionEventType:
		if typed != nil {
			redactProtocolDiagnostics(typed.Diagnostics)
		}
	}
	return event
}

func (s *redactingProtocolServer) actionServer() (tfprotov6.ActionServer, error) {
	server, ok := s.server.(tfprotov6.ActionServer)
	if !ok {
		return nil, fmt.Errorf("the provider server %T doesn't serve actions", s.server)
	}
	return server, nil
}

func (s *redactingProtocolServer) ValidateStateStoreConfig(ctx context.Context, req *tfprotov6.ValidateStateStoreConfigRequest) (*tfprotov6.ValidateStateStoreConfigResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ValidateStateStoreConfig(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ConfigureStateStore(ctx context.Context, req *tfprotov6.ConfigureStateStoreRequest) (*tfprotov6.ConfigureStateStoreResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ConfigureStateStore(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ReadStateBytes(ctx context.Context, req *tfprotov6.ReadStateBytesRequest) (*tfprotov6.ReadStateBytesStream, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	stream, err := server.ReadStateBytes(ctx, req)
	if stream != nil && stream.Chunks != nil {
		chunks := stream.Chunks
		stream.Chunks = func(yield func(tfprotov6.ReadStateByteChunk) bool) {
			chunks(func(chunk tfprotov6.ReadStateByteChunk) bool {
				redactProtocolDiagnostics(chunk.Diagnostics)
				return yield(chunk)
			})
		}
	}
	return stream, err
}

func (s *redactingProtocolServer) WriteStateBytes(ctx context.Context, req *tfprotov6.WriteStateBytesStream) (*tfprotov6.WriteStateBytesResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.WriteStateBytes(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) GetStates(ctx context.Context, req *tfprotov6.GetStatesRequest) (*tfprotov6.GetStatesResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.GetStates(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) DeleteState(ctx context.Context, req *tfprotov6.DeleteStateRequest) (*tfprotov6.DeleteStateResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.DeleteState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) LockState(ctx context.Context, req *tfprotov6.LockStateRequest) (*tfprotov6.LockStateResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.LockState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) UnlockState(ctx context.Context, req *tfprotov6.UnlockStateRequest) (*tfprotov6.UnlockStateResponse, error) {
	server, err := s.stateStoreServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.UnlockState(ctx, req)
	if resp != nil {
		redactProtocolDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) stateStoreServer() (tfprotov6.StateStoreServer, error) {
	server, ok := s.server.(tfprotov6.StateStoreServer)
	if !ok {
		return nil, fmt.Errorf("the provider server %T doesn't serve state stores", s.server)
	}
	return server, nil
}
