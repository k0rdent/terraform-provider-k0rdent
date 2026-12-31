package provider

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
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
	noToken := summary + noTokenCause
	refused := summary + refusedCredentialCause
	apiErr, _ := errors.AsType[*k0rdent.APIError](err)
	if errors.Is(err, context.Canceled) {
		diags.AddError(summary+" because the run was interrupted",
			"The run stopped while the provider was waiting for an access token."+errorRequestIDs(err))
		return true
	}
	if mintUnanswered(err) {
		diags.AddError(noToken, withoutInlineRequestID(err)+"\n\n"+unansweredMintAdvice(err)+errorRequestIDs(err))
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

const mintAdvice = "Check the configured endpoint and try again. If it keeps failing, report the token endpoint error to the platform team."

// mintUnanswered reports a token request that got no answer. Typed clients wrap
// that in an APIError without a status.
func mintUnanswered(err error) bool {
	apiErr, ok := errors.AsType[*k0rdent.APIError](err)
	return errors.Is(err, k0rdent.ErrTokenMint) && (!ok || apiErr.StatusCode == 0)
}

// unansweredMintAdvice is the next step after a token request that got no answer,
// or "" when the run was interrupted or there was an answer.
func unansweredMintAdvice(err error) string {
	if !mintUnanswered(err) || errors.Is(err, context.Canceled) {
		return ""
	}
	var certificate *tls.CertificateVerificationError
	untrusted := errors.As(err, &certificate)
	network, ok := errors.AsType[*net.OpError](err)
	toProxy := ok && network.Op == "proxyconnect"
	if refused, ok := errors.AsType[*proxyRefusal](err); ok {
		return refused.advice()
	}
	switch {
	case toProxy && untrusted:
		return "This machine can't verify the proxy's certificate. Check the address in HTTPS_PROXY. If the " +
			"certificate comes from a private certificate authority, add that authority to this machine's " +
			"trusted certificates."
	case toProxy:
		return "The provider couldn't connect to the proxy. Check the address in HTTPS_PROXY, and that the proxy " +
			"is running. If the endpoint doesn't need the proxy, add its host to NO_PROXY."
	case untrusted:
		return "This machine can't verify the endpoint's certificate. Check the host name in the configured " +
			"endpoint. If the certificate comes from a private certificate authority, or a proxy replaces it, add " +
			"that authority to this machine's trusted certificates."
	case errors.Is(err, errMintTimeout):
		return mintAdvice + " Check the token endpoint from the machine running Terraform or OpenTofu, using the network and proxy of that run. " +
			"Once the endpoint answers, run the same command again. If it applied a saved plan, make a new plan first."
	}
	return mintAdvice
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
