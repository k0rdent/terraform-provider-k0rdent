package acceptance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// The sweepers get their client here, so it has to apply the same rules a
// provider block with nothing in it would: the environment's targeting, and
// the same refusals.
func TestMetaFromEnvironmentReadsTheEnvironment(t *testing.T) {
	t.Setenv(provider.EnvVar("ENDPOINT"), "https://api.dev02.example.com")
	t.Setenv(provider.EnvVar("REGION"), "us-texas-1")
	t.Setenv(provider.EnvVar("PROJECT"), "demo")
	t.Setenv(provider.EnvVar("CLIENT_ID"), "sa-terraform@vendor.iam")
	t.Setenv(provider.EnvVar("CLIENT_SECRET"), "k0r_secret")
	t.Setenv(provider.EnvVar("API_KEY"), "")
	t.Setenv(provider.EnvVar("POLL_INTERVAL"), "")

	meta, err := sweepMeta(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if meta.Endpoint != "https://api.dev02.example.com" || meta.Region != "us-texas-1" || meta.Project != "demo" {
		t.Errorf("got endpoint %q, region %q, project %q", meta.Endpoint, meta.Region, meta.Project)
	}
	if meta.Client == nil {
		t.Error("no client")
	}
}

func TestMetaFromEnvironmentRefusesWhatThePlanWould(t *testing.T) {
	t.Setenv(provider.EnvVar("ENDPOINT"), "http://api.dev02.example.com")
	t.Setenv(provider.EnvVar("CLIENT_ID"), "sa-terraform@vendor.iam")
	t.Setenv(provider.EnvVar("CLIENT_SECRET"), "k0r_secret")
	t.Setenv(provider.EnvVar("API_KEY"), "")
	t.Setenv(provider.EnvVar("POLL_INTERVAL"), "")

	_, err := sweepMeta(t.Context())
	if err == nil {
		t.Fatal("a plain-http remote endpoint was accepted")
	}
	if !strings.Contains(err.Error(), "http") {
		t.Errorf("the refusal doesn't say what was wrong: %v", err)
	}
}

func sweepMeta(ctx context.Context) (*provider.Meta, error) {
	var resp fwprovider.ConfigureResponse
	provider.New("sweep")().Configure(ctx, fwprovider.ConfigureRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		var problems []string
		for _, d := range resp.Diagnostics.Errors() {
			problems = append(problems, d.Summary()+": "+d.Detail())
		}
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	meta, ok := resp.ResourceData.(*provider.Meta)
	if !ok {
		return nil, fmt.Errorf("provider returned resource data of type %T, want *provider.Meta", resp.ResourceData)
	}
	return meta, nil
}
