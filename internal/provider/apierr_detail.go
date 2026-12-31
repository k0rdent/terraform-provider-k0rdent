package provider

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func apiErrorDetail(apiErr *k0rdent.APIError) string {
	return apiErrorDetailGuided(apiErr, true)
}

func apiErrorDetailGuided(apiErr *k0rdent.APIError, guided bool) string {
	var next string
	if guided {
		next = guidanceFor(apiErr)
	}
	return apiErrorDetailNext(apiErr, next)
}

func apiErrorDetailNext(apiErr *k0rdent.APIError, next string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The platform answered %s.", apiErr.Status)
	if apiErr.Message != "" {
		fmt.Fprintf(&b, "\n\n%s", apiErr.Message)
	}
	if apiErr.Reason != "" {
		fmt.Fprintf(&b, "\n\nReason: %s", apiErr.Reason)
	}
	if reasons := apiErr.DetailReasons(); len(reasons) > 0 {
		fmt.Fprintf(&b, "\nDetail reasons: %s", strings.Join(reasons, ", "))
	}
	writeQuotaRefusals(&b, apiErr)
	if advice := regionMismatchAdvice(apiErr); advice != "" {
		fmt.Fprintf(&b, "\n\n%s", advice)
	}
	if next != "" {
		fmt.Fprintf(&b, "\n\n%s", next)
	}
	b.WriteString(diagnosticRequestIDs(apiErr.Attempt, apiErr.RequestID))
	if apiErr.LastIncompleteAttempt != 0 {
		fmt.Fprintf(&b, "\n\nAttempt %d failed without a complete response.", apiErr.LastIncompleteAttempt)
	}
	switch {
	case apiErr.Envelope == k0rdent.EnvelopeGateway && apiErr.StatusCode >= http.StatusInternalServerError:
		b.WriteString("\n\nThe API gateway answered this request. " +
			"The request may still have reached the service and taken effect.")
	case apiErr.Envelope == k0rdent.EnvelopeGateway:
		b.WriteString("\n\nThe API gateway answered this, so the request didn't reach the service. " +
			"The gateway's answers describe an authentication, authorization or routing decision.")
	case apiErr.StatusCode == http.StatusNotFound && !apiErr.IsServiceNotFound():
		b.WriteString("\n\nThis 404 came without the service's error envelope, so a router or region " +
			"guard in front of the service answered it and the request didn't reach the service.")
	}

	return b.String()
}

func aKind(kind string) string {
	if kind != "" && strings.ContainsRune("aeiou", rune(kind[0])) {
		return "An " + kind
	}
	return "A " + kind
}

func aKindMidSentence(kind string) string {
	s := aKind(kind)
	return strings.ToLower(s[:1]) + s[1:]
}
