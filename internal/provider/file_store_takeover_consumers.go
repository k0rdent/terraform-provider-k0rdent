package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func fileStoreConsumerOmissions(ctx context.Context, want, have types.Map) diag.Diagnostics {
	var ds diag.Diagnostics
	if leftOut(want) || leftOut(have) {
		return ds
	}
	var prior map[string]fileStoreConsumerModel
	ds.Append(have.ElementsAs(ctx, &prior, false)...)
	for _, next := range consumersOf(ctx, want, &ds) {
		for _, field := range omittedConsumerFields(next.fileStoreConsumerModel, prior[next.ref]) {
			at := path.Root(nameConsumers).AtMapKey(next.ref)
			for _, name := range field {
				at = at.AtName(name)
			}
			ds.AddAttributeError(at, "The takeover leaves out a file store consumer setting", redactDiagnosticText(fmt.Sprintf(
				"The existing grant for %q has `%s`. Nothing was sent to update the file store. Copy the current value "+
					"into the grant and run `terraform apply` again. After the takeover succeeds, you can remove the setting, "+
					"check the change with `terraform plan`, and run `terraform apply`.",
				next.ref, strings.Join(field, "."))))
		}
	}
	return ds
}

func omittedConsumerFields(want, have fileStoreConsumerModel) [][]string {
	var fields [][]string
	if want.MountPath.IsNull() && !have.MountPath.IsNull() {
		fields = append(fields, []string{nameMountPath})
	}
	if have.Network == nil {
		return fields
	}
	if want.Network == nil {
		return append(fields, []string{nameNetwork})
	}
	if !want.Network.Type.Equal(have.Network.Type) {
		return fields
	}
	if want.Network.MacAddress.IsNull() && !have.Network.MacAddress.IsNull() {
		fields = append(fields, []string{nameNetwork, nameMACAddress})
	}
	if want.Network.GUID.IsNull() && !have.Network.GUID.IsNull() {
		fields = append(fields, []string{nameNetwork, "guid"})
	}
	return fields
}
