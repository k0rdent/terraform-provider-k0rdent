package repocheck

import (
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/zclconf/go-cty/cty"
)

var registryHCLExample = regexp.MustCompile("(?ms)^[ \t]*\x60\x60\x60(?:hcl|terraform)[ \t]*\n(.*?)^[ \t]*\x60\x60\x60[ \t]*$")
var registryInlineRemovedExample = regexp.MustCompile("\x60(removed[ \t]*\\{[^\x60\n]*)\x60")

func hasRemovedBlockExample(t *testing.T, text, name string) bool {
	t.Helper()
	for _, example := range registryHCLExample.FindAllStringSubmatch(text, -1) {
		if hasStatePreservingRemovedBlock(t, example[1], name) {
			return true
		}
	}
	return false
}

func hasStatePreservingRemovedBlock(t *testing.T, example, name string) bool {
	t.Helper()
	file, diags := hclsyntax.ParseConfig([]byte(example), "removed block example", hcl.InitialPos)
	if diags.HasErrors() {
		return false
	}
	body, ok := file.Body.(*hclsyntax.Body)
	if !ok {
		t.Fatalf("removed block example parsed as %T, want *hclsyntax.Body", file.Body)
	}
	for _, block := range body.Blocks {
		from := block.Body.Attributes["from"]
		if block.Type != "removed" || len(block.Labels) != 0 || from == nil {
			continue
		}
		addr, diags := hcl.AbsTraversalForExpr(from.Expr)
		if diags.HasErrors() || len(addr) != 2 || addr.RootName() != name {
			continue
		}
		if _, ok := addr[1].(hcl.TraverseAttr); !ok {
			continue
		}
		for _, lifecycle := range block.Body.Blocks {
			destroy := lifecycle.Body.Attributes["destroy"]
			if lifecycle.Type == "lifecycle" && len(lifecycle.Labels) == 0 && destroy != nil {
				value, diags := destroy.Expr.Value(nil)
				if !diags.HasErrors() && value.RawEquals(cty.False) {
					return true
				}
			}
		}
	}
	return false
}

func changelogHasStatePreservingRemoval(t *testing.T, note, line, name string) bool {
	t.Helper()
	if negatedRemoval.MatchString(note) {
		return false
	}
	// The release-note renderer takes one line per entry. An inline
	// code example can write its HCL line breaks as literal \n.
	for _, example := range registryInlineRemovedExample.FindAllStringSubmatch(line, -1) {
		if hasStatePreservingRemovedBlock(t, strings.ReplaceAll(example[1], `\n`, "\n"), name) {
			return true
		}
	}
	return hasRemovedBlockExample(t, note, name)
}
