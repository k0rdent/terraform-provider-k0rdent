package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

func (s *redactingProtocolServer) ValidateListResourceConfig(ctx context.Context, req *tfprotov6.ValidateListResourceConfigRequest) (*tfprotov6.ValidateListResourceConfigResponse, error) {
	server, err := s.listResourceServer()
	if err != nil {
		return nil, err
	}
	resp, err := server.ValidateListResourceConfig(ctx, req)
	if resp != nil {
		resp.Diagnostics = s.platformDiagnostics(resp.Diagnostics)
	}
	return resp, err
}

func (s *redactingProtocolServer) ListResource(ctx context.Context, req *tfprotov6.ListResourceRequest) (*tfprotov6.ListResourceServerStream, error) {
	server, err := s.listResourceServer()
	if err != nil {
		return nil, err
	}
	stream, err := server.ListResource(s.deprecations.context(ctx), req)
	if stream != nil && stream.Results != nil {
		results := stream.Results
		stream.Results = func(yield func(tfprotov6.ListResourceResult) bool) {
			for result := range results {
				result.Diagnostics = s.platformDiagnostics(result.Diagnostics)
				if !yield(result) {
					return
				}
			}
			if diags := s.platformDiagnostics(nil); len(diags) != 0 {
				yield(tfprotov6.ListResourceResult{Diagnostics: diags})
			}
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
