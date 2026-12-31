//go:build unix

package acceptance

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestAccAdvice_WindowsInstanceKeys(t *testing.T) {
	fakeOnly(t, "it imports clusters at a version seeded by the fake")
	t.Parallel()
	const quoteKey, tabKey = `a"test`, "a\test"
	const quoteID, tabID = "acc-quote-key", "acc-tab-key"
	c := newCLIRun(t)
	config := strings.Replace(taintedObject(clusterType, quoteID, "made elsewhere"), fmt.Sprintf("%q", quoteID), "each.value", 1)
	config = strings.Replace(config, `"test" {`, fmt.Sprintf("\"test\" {\n  for_each = { %q = %q, %q = %q }", quoteKey, quoteID, tabKey, tabID), 1)
	c.write(config)
	for _, id := range []string{quoteID, tabID} {
		t.Cleanup(func() { removeFromFake(t, id) })
	}
	c.destroyOnCleanup()
	addresses := []string{fmt.Sprintf("%s.test[%q]", clusterType, quoteKey), fmt.Sprintf("%s.test[%q]", clusterType, tabKey)}
	for i, id := range []string{quoteID, tabID} {
		if err := postFake(clusterCollection, fmt.Sprintf(`{"id":%q,"clusterType":%q,"displayName":"made elsewhere"}`, id, clusterTypeV2)); err != nil {
			t.Fatal(err)
		}
		awaitFakeState(t, clusterAPIPath(id), "active")
		c.must("import", addresses[i], id)
		c.must("taint", addresses[i])
	}
	advice := flatText(c.must("plan"))
	_, command, found := strings.Cut(advice, "In Windows cmd.exe, use `terraform untaint ")
	argument, _, closed := strings.Cut(command, "`")
	if !found || !closed || argument != `"<address>"` {
		t.Fatalf("the plan has no Windows untaint command:\n%s", advice)
	}
	for _, address := range addresses {
		c.must("taint", address)
		encoded := strings.Replace(argument, "<address>", windowsAddressFromAdvice(advice, address), 1)
		decoded := decodeAdviceWindowsAddress(encoded)
		out := c.must("untaint", decoded)
		if !strings.Contains(out, "Resource instance "+address+" has been successfully untainted") {
			t.Errorf("the Windows command for %s selected a different instance:\n%s", address, out)
		}
	}
	mustSay(t, "Windows address advice", advice, "Keep the outer double quotes.",
		"Double any backslashes immediately before a quote or at the end of the address.",
		"Add one backslash before each quote inside the address.")
}

var windowsAddressQuote = regexp.MustCompile(`\\*"`)

func windowsAddressFromAdvice(advice, address string) string {
	if strings.Contains(advice, "Double any backslashes immediately before a quote or at the end of the address.") {
		address = windowsAddressQuote.ReplaceAllStringFunc(address, func(quote string) string {
			return strings.Repeat(`\`, 2*(len(quote)-1)+1) + `"`
		})
		address += strings.Repeat(`\`, len(address)-len(strings.TrimRight(address, `\`)))
	} else {
		address = strings.ReplaceAll(address, `"`, `\"`)
	}
	return address
}

// Each pair of backslashes before a quote decodes to one backslash. An
// unpaired backslash makes the quote literal.
func decodeAdviceWindowsAddress(argument string) string {
	var decoded strings.Builder
	for {
		part, rest, found := strings.Cut(argument, `"`)
		if !found {
			decoded.WriteString(part)
			return decoded.String()
		}
		text := strings.TrimRight(part, `\`)
		slashes := len(part) - len(text)
		decoded.WriteString(text)
		decoded.WriteString(strings.Repeat(`\`, slashes/2))
		if slashes%2 == 1 {
			decoded.WriteByte('"')
		}
		argument = rest
	}
}
