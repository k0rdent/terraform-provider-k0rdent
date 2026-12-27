package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// An object deleted out of band while an update reads it back is an error
// that names it, never an empty row in state. The update changes only the
// delete timeout, which every kind has.
func TestAnUpdateThatFindsTheObjectGoneSaysSo(t *testing.T) {
	for _, kind := range []string{"network", "subnet", "security group", "VPC peering", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRun(t, kind)
			platform.createState = "active"
			run.config = withOperationTimeout(t, run.config, "create", "30s")
			null := tftypes.NewValue(run.obj, nil)
			created := run.apply(context.Background(), null, run.plan(null, nil))
			if errs := diagnosticErrors(created.diags); len(errs) > 0 {
				t.Fatalf("the create failed: %v", errs)
			}
			run.config = withOperationTimeout(t, run.config, "delete", "1h")
			update := run.plan(created.state, created.private)
			platform.reap()
			got := run.apply(context.Background(), created.state, update)
			containsAll(t, "the update's error", strings.Join(diagnosticErrors(got.diags), "\n"),
				"The "+kind+" disappeared during the update", "after the change answered 404")
		})
	}
}

func withOperationTimeout(t *testing.T, config tftypes.Value, operation, d string) tftypes.Value {
	t.Helper()
	var attrs, limits map[string]tftypes.Value
	if err := config.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["timeouts"].As(&limits); err != nil {
		t.Fatal(err)
	}
	limits[operation] = tftypes.NewValue(tftypes.String, d)
	attrs["timeouts"] = tftypes.NewValue(attrs["timeouts"].Type(), limits)
	return tftypes.NewValue(config.Type(), attrs)
}
