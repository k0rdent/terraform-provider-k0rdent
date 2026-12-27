package provider

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	noTokenCause           = " because the provider couldn't get an access token"
	refusedCredentialCause = " because the platform refused the provider's credential"
)

func addMintError(diags *diag.Diagnostics, summary string, err error) bool {
	if !errors.Is(err, k0rdent.ErrTokenMint) {
		return false
	}
	const mintAdvice = "Check the configured endpoint and try again. If it keeps failing, report the token endpoint error to the platform team."
	noToken := summary + noTokenCause
	refused := summary + refusedCredentialCause
	var apiErr *k0rdent.APIError
	if !errors.As(err, &apiErr) {
		diags.AddError(noToken, withoutInlineRequestID(err)+"\n\n"+mintAdvice+errorRequestIDs(err))
		return true
	}
	switch apiErr.StatusCode {
	case http.StatusUnauthorized:
		diags.AddError(refused,
			apiErrorDetail(apiErr)+"\n\n"+fmt.Sprintf(
				"The token endpoint doesn't accept the credential in %s and %s, or %s. Check that it's "+
					"the one issued for this endpoint, and that its service account is still enabled and "+
					"the credential hasn't been deleted. Running again won't help until it's fixed.",
				EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey)))
	case http.StatusForbidden:
		diags.AddError(refused,
			apiErrorDetail(apiErr)+"\n\n"+
				"The token endpoint accepted the credential and won't issue it a token. "+
				"The platform's answer above says why.")
	case http.StatusTooManyRequests:
		diags.AddError(noToken,
			apiErrorDetailNext(apiErr, mintThrottledAdvice(err, apiErr)))
	default:
		advice := guidanceFor(apiErr)
		if advice == "" && apiErr.Unwrap() == nil {
			advice = mintAdvice
		}
		diags.AddError(noToken, apiErrorDetailNext(apiErr, advice))
	}
	return true
}

const mintsPerMinute = 10

func mintThrottledAdvice(err error, apiErr *k0rdent.APIError) string {
	var waits string
	next := "Run again in a minute."
	if refused, ok := errors.AsType[*refusedWaitError](err); ok {
		w := refused.waits()
		waits = strings.ToUpper(w[:1]) + w[1:] + ".\n\n"
		next = "Wait as long as the platform asked, then run again."
	}
	if apiErr.Header.Get("Retry-After") == "" {
		return waits + "This 429 came without a Retry-After, so it's the gateway's limit on requests from " +
			"one client address. Every run from that address shares it. Run fewer at once from one " +
			"address, or apply again in a minute."
	}
	return waits + fmt.Sprintf("The token service limits both requests for one credential and, where enabled, "+
		"failed credential checks from one client address. The response gives the wait for either limit.\n\n"+
		"Check for invalid or expired credentials in runs from this address. A credential gets %[1]d access tokens a minute by default, "+
		"and refused requests count too. Each provider block that calls the platform, aliases included, asks for its own token. "+
		"If concurrent runs share the same credential, start them further apart or give pipelines that run at the same time credentials of their own.\n\n"+
		"%[2]s", mintsPerMinute, next)
}
