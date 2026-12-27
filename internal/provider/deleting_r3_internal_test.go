package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestCreateReadOfDeletingFailsAsTeardown(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRun(t, kind)
			platform.createState = "deleting"
			null := tftypes.NewValue(run.obj, nil)
			got := run.apply(context.Background(), null, run.plan(null, nil))
			errs := strings.Join(diagnosticErrors(got.diags), "\n")
			if !strings.Contains(errs, "torn down") {
				t.Errorf("the create didn't surface teardown: %s", errs)
			}
			if strings.Contains(errs, "still being created") {
				t.Errorf("the create described teardown as provisioning: %s", errs)
			}
			if deletes := platform.sent(http.MethodDelete, ""); deletes != 0 {
				t.Errorf("the create sent %d deletes during teardown", deletes)
			}
		})
	}
}

// Terraform refreshes and plans before a destroy, so neither may fail here.
func TestMarkedCreateOfDeletingWarnsUntilApply(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(run, platform)
			platform.set("deleting")
			resp, err := run.ps.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
				TypeName: run.typeName, CurrentState: run.dynamic(first.state), Private: first.private,
			})
			if err != nil {
				t.Fatal(err)
			}
			if errs := diagnosticErrors(resp.Diagnostics); len(errs) != 0 {
				t.Fatalf("the refresh failed: %v", errs)
			}
			if text := protoDiagText(resp.Diagnostics); !strings.Contains(text, createTeardownSummary) {
				t.Errorf("the marked deleting refresh was silent: %s", text)
			}
			prior, private := run.read(first.state, first.private)
			got := run.apply(context.Background(), prior, run.plan(prior, private))
			if errs := strings.Join(diagnosticErrors(got.diags), "\n"); !strings.Contains(errs, createTeardownSummary) {
				t.Errorf("the apply didn't refuse: %s", errs)
			}
			for _, method := range []string{http.MethodDelete, http.MethodPatch, http.MethodPut} {
				if n := platform.sent(method, ""); n != 0 {
					t.Errorf("sent %d %s requests to the deleting object", n, method)
				}
			}
		})
	}
}
