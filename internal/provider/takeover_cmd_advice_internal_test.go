package provider

import (
	"strings"
	"testing"
)

func TestMovingObjectAdviceIncludesWindowsCommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ advice, windows string }{
		{recreateAdvice("security group", "k0rdent_security_group"), `terraform apply -replace="<address>"`},
		{keepObjectAdvice, `terraform state rm "<old address>"`},
		{deleteMovingAdvice, `terraform destroy -target="<old address>"`},
		{webhookDeposedAdvice, `terraform state show "<old address>"`},
		{webhookDeposedAdvice, `terraform state rm "<old address>"`},
		{webhookDeposedAdvice, `terraform import "<old address>" "<current id>"`},
	} {
		if !strings.Contains(tc.advice, "cmd.exe") || !strings.Contains(tc.advice, tc.windows) {
			t.Errorf("cmd.exe example %q is missing from:\n%s", tc.windows, tc.advice)
		}
	}
}

func TestShellCommandsQuotesBothStateMoveAddresses(t *testing.T) {
	t.Parallel()
	const posix = `terraform state mv 'module.site.k0rdent_network.example[0]' 'module.site.k0rdent_network.example["blue"]'`
	const windows = `terraform state mv "module.site.k0rdent_network.example[0]" "module.site.k0rdent_network.example[\"blue\"]"`
	containsAll(t, "state move advice", shellCommands(posix), posix, windows)
}

func TestShellCommandsRoundTripsWindowsArgument(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{`test["a\"test"]`, `test["a\\"]`, `path with spaces\`, `path\segment`, ""} {
		advice := shellCommands("terraform state show '" + arg + "'")
		_, windows, ok := strings.Cut(advice, "in Windows cmd.exe, use `terraform state show ")
		encoded, _, end := strings.Cut(windows, "`, keep")
		if !ok || !end {
			t.Fatalf("Windows command missing from %q", advice)
		}
		if got := decodeWindowsArgument(t, encoded); got != arg {
			t.Errorf("decoded %q as %q, want %q", encoded, got, arg)
		}
	}
}

func decodeWindowsArgument(t *testing.T, encoded string) string {
	t.Helper()
	rest, quoted := strings.CutPrefix(encoded, `"`)
	if !quoted {
		t.Fatalf("missing opening quote in %q", encoded)
	}
	var decoded strings.Builder
	for len(rest) > 0 {
		text, _, found := strings.Cut(rest, `"`)
		if !found {
			break
		}
		plain := strings.TrimRight(text, `\`)
		slashes := len(text) - len(plain)
		decoded.WriteString(plain)
		decoded.WriteString(strings.Repeat(`\`, slashes/2))
		rest = rest[len(text)+1:]
		if slashes%2 == 0 {
			if rest != "" {
				t.Errorf("text after closing quote in %q: %q", encoded, rest)
			}
			return decoded.String()
		}
		decoded.WriteByte('"')
	}
	t.Errorf("missing closing quote in %q", encoded)
	return decoded.String()
}
