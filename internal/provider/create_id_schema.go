package provider

import (
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
)

func hardwareIDAttribute(name string) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true,
		MarkdownDescription: name +
			" name, the one the platform shows, and the id this resource is imported by. Lower-case " +
			"letters, digits and hyphens, starting with a letter. The plan can use this ID to look up the " +
			"resource before create. If a create stopped waiting, the platform may still be building it. " +
			"A replacement plan warns when that create can resume, and gives the untaint or busy-policy steps.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		Validators:    idValidators(),
	}
}

func derivableIDAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:            true,
		Computed:            true,
		MarkdownDescription: description + " With neither, the provider makes one up, `tf-` and 20 hex digits, which is known after apply.",
		PlanModifiers: []planmodifier.String{
			stringplanmodifier.RequiresReplace(),
			stringplanmodifier.UseStateForUnknown(),
		},
		Validators: idValidators(),
	}
}
