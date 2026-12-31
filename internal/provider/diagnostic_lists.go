package provider

import "github.com/hashicorp/terraform-plugin-framework/diag"

// explained adds a paragraph to each error in found.
func explained(found diag.Diagnostics, outcome string) (out diag.Diagnostics) {
	for _, d := range found {
		if d.Severity() == diag.SeverityError {
			text := diag.NewErrorDiagnostic(d.Summary(), d.Detail()+"\n\n"+outcome)
			if attributed, ok := d.(diag.DiagnosticWithPath); ok {
				d = diag.WithPath(attributed.Path(), text)
			} else {
				d = text
			}
		}
		out.Append(d)
	}
	return out
}
