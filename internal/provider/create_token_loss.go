package provider

import (
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// taintedWithoutToken adds the taint and the way to keep the object to a
// create's errors about its token. The object was accepted and may be healthy,
// so an apply that follows only the token advice would replace it.
func taintedWithoutToken(diags diag.Diagnostics, kind, resourceName string) diag.Diagnostics {
	return withErrorsAdvised(diags, func(d diag.Diagnostic) bool {
		return strings.HasSuffix(d.Summary(), noTokenCause) || strings.HasSuffix(d.Summary(), refusedCredentialCause)
	}, fmt.Sprintf("Nothing was cancelled or deleted. The %s is in state, and Terraform marks it tainted because "+
		"its create returned this error. Once the provider can get a token, keep it as follows. ", kind)+untaintAdvice(kind, resourceName))
}

// taintedAfterFailedRead adds the taint and the way to keep the object to a
// create's errors when a read failed after the platform accepted the create.
// An error that already has those steps stays as it is.
func taintedAfterFailedRead(diags diag.Diagnostics, kind, resourceName string) diag.Diagnostics {
	var out diag.Diagnostics
	for _, d := range diags {
		if d.Severity() == diag.SeverityError && !strings.Contains(d.Detail(), "terraform untaint") {
			d = diag.NewErrorDiagnostic(d.Summary(), strings.Replace(d.Detail(), applyAgainLater, "", 1)+"\n\n"+
				fmt.Sprintf("Nothing was cancelled or deleted. The %s is in state, and Terraform marks it tainted because "+
					"its create returned this error. ", kind)+untaintAdvice(kind, resourceName))
		}
		out.Append(d)
	}
	return out
}

// failedReadOf reports whether a create's wait ended on a read that failed. A
// timeout, an interrupt, a failure, a teardown, a missing object or another
// object under the ID needs other advice.
func failedReadOf(waitErr error) bool {
	var mismatch pinUIDError
	if waitErr == nil || stillRunning(waitErr) || failedWhenStopped(waitErr) || refusedByPlatform(waitErr) {
		return false
	}
	if apiErr, ok := errors.AsType[*k0rdent.APIError](waitErr); ok && apiErr.IsServiceNotFound() {
		return false
	}
	return !goingAway(stoppedCreateState(waitErr)) && !errors.As(waitErr, &mismatch)
}

func withErrorsAdvised(diags diag.Diagnostics, applies func(diag.Diagnostic) bool, advice string) diag.Diagnostics {
	var out diag.Diagnostics
	for _, d := range diags {
		if d.Severity() == diag.SeverityError && applies(d) {
			d = diag.NewErrorDiagnostic(d.Summary(), d.Detail()+"\n\n"+advice)
		}
		out.Append(d)
	}
	return out
}
