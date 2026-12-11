package provider

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

var bearerValue = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]+`)

// Match raw and trimmed credentials before escaping controls. See ADR 7.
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

func isEscapedControl(r rune) bool {
	return (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Cf)
}
