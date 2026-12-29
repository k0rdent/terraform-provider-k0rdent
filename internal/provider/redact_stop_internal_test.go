package provider

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type stopProtocolDelegate struct {
	tfprotov6.ProviderServer
	started  chan struct{}
	applyCtx context.Context
}

func (*stopProtocolDelegate) StopProvider(context.Context, *tfprotov6.StopProviderRequest) (*tfprotov6.StopProviderResponse, error) {
	return &tfprotov6.StopProviderResponse{}, nil
}

func (d *stopProtocolDelegate) interruptedMint(ctx context.Context) []*tfprotov6.Diagnostic {
	mintStarted := ctx.Err() == nil
	close(d.started)
	<-ctx.Done()
	err := ctx.Err()
	if mintStarted {
		err = errors.Join(k0rdent.ErrTokenMint, context.Cause(ctx))
	}
	var diags diag.Diagnostics
	addTypedAPIError(&diags, "get the object", err)
	return []*tfprotov6.Diagnostic{{
		Severity: tfprotov6.DiagnosticSeverityError,
		Summary:  diags[0].Summary(),
		Detail:   diags[0].Detail(),
	}}
}

func (d *stopProtocolDelegate) ReadResource(ctx context.Context, _ *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	return &tfprotov6.ReadResourceResponse{Diagnostics: d.interruptedMint(ctx)}, nil
}

func (d *stopProtocolDelegate) ReadDataSource(ctx context.Context, _ *tfprotov6.ReadDataSourceRequest) (*tfprotov6.ReadDataSourceResponse, error) {
	return &tfprotov6.ReadDataSourceResponse{Diagnostics: d.interruptedMint(ctx)}, nil
}

func (d *stopProtocolDelegate) PlanResourceChange(ctx context.Context, _ *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	return &tfprotov6.PlanResourceChangeResponse{Diagnostics: d.interruptedMint(ctx)}, nil
}

func (d *stopProtocolDelegate) ApplyResourceChange(ctx context.Context, _ *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	d.applyCtx = ctx
	return &tfprotov6.ApplyResourceChangeResponse{}, ctx.Err()
}

func TestProtocolStopCancelsReadsAndPlans(t *testing.T) {
	for _, method := range []struct {
		name string
		call func(context.Context, tfprotov6.ProviderServer) ([]*tfprotov6.Diagnostic, error)
	}{
		{"ReadResource", func(ctx context.Context, server tfprotov6.ProviderServer) ([]*tfprotov6.Diagnostic, error) {
			resp, err := server.ReadResource(ctx, &tfprotov6.ReadResourceRequest{})
			if err != nil {
				return nil, err
			}
			return resp.Diagnostics, nil
		}},
		{"ReadDataSource", func(ctx context.Context, server tfprotov6.ProviderServer) ([]*tfprotov6.Diagnostic, error) {
			resp, err := server.ReadDataSource(ctx, &tfprotov6.ReadDataSourceRequest{})
			if err != nil {
				return nil, err
			}
			return resp.Diagnostics, nil
		}},
		{"PlanResourceChange", func(ctx context.Context, server tfprotov6.ProviderServer) ([]*tfprotov6.Diagnostic, error) {
			resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{})
			if err != nil {
				return nil, err
			}
			return resp.Diagnostics, nil
		}},
	} {
		for _, order := range []struct {
			name      string
			stopFirst bool
		}{{"stop first", true}, {"call first", false}} {
			t.Run(method.name+"/"+order.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					delegate := &stopProtocolDelegate{started: make(chan struct{})}
					server := WrapProtocolServer(delegate)
					stop := func() {
						t.Helper()
						if _, err := server.StopProvider(t.Context(), &tfprotov6.StopProviderRequest{}); err != nil {
							t.Fatal(err)
						}
					}
					if order.stopFirst {
						stop()
					}
					type result struct {
						diags []*tfprotov6.Diagnostic
						err   error
					}
					done := make(chan result, 1)
					go func() {
						diags, err := method.call(ctx, server)
						done <- result{diags, err}
					}()
					synctest.Wait()
					select {
					case <-delegate.started:
					default:
						t.Fatal("the wrapped RPC did not start")
					}
					if !order.stopFirst {
						select {
						case <-done:
							t.Fatal("the RPC returned before StopProvider")
						default:
						}
						stop()
						synctest.Wait()
					}
					select {
					case got := <-done:
						if got.err != nil {
							t.Fatal(got.err)
						}
						message := protoDiagText(got.diags)
						if !strings.Contains(message, "because the run was interrupted") || strings.Contains(message, "Check the configured endpoint") {
							t.Fatalf("the RPC should report the interruption, got %q", message)
						}
					default:
						t.Fatal("the RPC was still blocked after StopProvider")
					}
				})
			})
		}
	}
}

func TestProtocolStopLeavesLaterApplyContextActive(t *testing.T) {
	delegate := &stopProtocolDelegate{}
	server := WrapProtocolServer(delegate)
	ctx := t.Context()
	if _, err := server.StopProvider(ctx, &tfprotov6.StopProviderRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := server.ApplyResourceChange(ctx, &tfprotov6.ApplyResourceChangeRequest{}); err != nil {
		t.Fatal(err)
	}
	if delegate.applyCtx == nil || delegate.applyCtx.Err() != nil {
		t.Fatal("the wrapped apply did not receive an active context")
	}
}
