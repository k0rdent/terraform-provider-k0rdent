package provider

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var bearerValue = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]+`)

// The final boundary before an API failure reaches Terraform output, TF_LOG
// included, so the platform's control characters are escaped here too.
//
// Both the raw and the trimmed form are replaced: resolveSettings trims every
// variable, so a secret exported with a trailing newline travels trimmed.
func redactDiagnosticText(text string) string {
	for _, name := range []string{EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey)} {
		value := os.Getenv(name)
		if value == "" {
			continue
		}
		text = strings.ReplaceAll(text, value, "[REDACTED]")
		if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != value {
			text = strings.ReplaceAll(text, trimmed, "[REDACTED]")
		}
	}
	return escapeControl(bearerValue.ReplaceAllString(text, "Bearer [REDACTED]"))
}

// Shows each control character the way %q would, `\x1b` for an ESC, so a terminal
// prints it instead of acting on it: an escape sequence could recolour the console,
// rewrite the window title or erase the lines above. Newline and tab lay a
// diagnostic out, and stay.
//
// It runs after redaction so a secret is matched as it was sent. Text with no
// control character keeps its invalid UTF-8 bytes, which terraform-plugin-go
// replaces before sending a diagnostic either way.
func escapeControl(text string) string {
	if strings.IndexFunc(text, isEscapedControl) < 0 {
		return text
	}
	var b strings.Builder
	for _, r := range text {
		if isEscapedControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// A control character other than newline and tab, or a line separator, paragraph
// separator or format character such as a bidi override: those aren't control
// characters and still reorder what's shown.
func isEscapedControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}
