package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (s *redactingProtocolServer) ValidateActionConfig(ctx context.Context, req *tfprotov6.ValidateActionConfigRequest) (*tfprotov6.ValidateActionConfigResponse, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ValidateActionConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) PlanAction(ctx context.Context, req *tfprotov6.PlanActionRequest) (*tfprotov6.PlanActionResponse, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.PlanAction(s.deprecations.context(ctx), req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) InvokeAction(ctx context.Context, req *tfprotov6.InvokeActionRequest) (*tfprotov6.InvokeActionServerStream, error) {
	server, err := s.actionServer()
	if err != nil {
		return nil, err
	}
	stream, err := server.InvokeAction(s.deprecations.context(ctx), req)
	if stream != nil && stream.Events != nil {
		events := stream.Events
		stream.Events = func(yield func(tfprotov6.InvokeActionEvent) bool) {
			events(func(event tfprotov6.InvokeActionEvent) bool {
				return yield(s.redactInvokeActionEvent(event))
			})
		}
	}
	return stream, err
}

func (s *redactingProtocolServer) redactInvokeActionEvent(event tfprotov6.InvokeActionEvent) tfprotov6.InvokeActionEvent {
	switch typed := event.Type.(type) {
	case tfprotov6.ProgressInvokeActionEventType:
		typed.Message = escapeControl(k0rdent.RedactDiagnosticText(typed.Message))
		event.Type = typed
	case *tfprotov6.ProgressInvokeActionEventType:
		if typed != nil {
			typed.Message = escapeControl(k0rdent.RedactDiagnosticText(typed.Message))
		}
	case tfprotov6.CompletedInvokeActionEventType:
		typed.Diagnostics = s.platformDiagnostics(typed.Diagnostics)
		event.Type = typed
	case *tfprotov6.CompletedInvokeActionEventType:
		if typed != nil {
			typed.Diagnostics = s.platformDiagnostics(typed.Diagnostics)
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
