package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// described is a validator's or plan modifier's text, which the registry page
// shows (schema_docs.go). Markdown has nothing to add to it.
type described string

func (d described) Description(context.Context) string         { return string(d) }
func (d described) MarkdownDescription(context.Context) string { return string(d) }

// stringCheck is a string validator that passes a null or unknown value, and
// refuses one that check answers a summary for.
type stringCheck struct {
	described
	check func(raw string) (summary, detail string)
}

func (c stringCheck) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if summary, detail := c.check(req.ConfigValue.ValueString()); summary != "" {
		// Local: configuration validation, no request made.
		resp.Diagnostics.AddAttributeError(req.Path, summary, detail)
	}
}
