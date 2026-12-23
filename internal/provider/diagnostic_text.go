package provider

import (
	"os"
	"unicode"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Match raw and trimmed credentials before escaping controls. See ADR 7.
func redactDiagnosticText(text string) string {
	return escapeControl(redactDiagnosticCredentials(text))
}

func redactDiagnosticCredentials(text string) string {
	for _, name := range []string{EnvVar(envClientSecret), EnvVar(envAPIKey)} {
		k0rdent.RegisterDiagnosticSecret(os.Getenv(name))
	}
	return k0rdent.RedactDiagnosticText(text)
}

func escapeControl(text string) string {
	return k0rdent.EscapeDiagnosticControl(text)
}

func isEscapedControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}
