package fake

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"testing"
)

func TestDocumentedSubnetPoolReferenceWorks(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/design/fake-api-operations.md")
	if err != nil {
		t.Fatal(err)
	}
	example := regexp.MustCompile("`addressPool`[^.]*`(/v1/[^`]+)`").FindSubmatch(doc)
	if example == nil {
		t.Fatal("the fake API design has no regional URI example for a subnet's addressPool")
	}
	s := newState()
	if code, out := in(t, s.createNetwork, http.MethodPost, "r", "p", nil,
		`{"id":"n","type":"evpn","evpn":{"type":"l3vpn"}}`); code != http.StatusCreated {
		t.Fatalf("create network: %d %v", code, out)
	}
	body := fmt.Sprintf(`{"id":"s","addressPool":%q,"prefixLength":24}`, string(example[1]))
	if code, out := in(t, s.createSubnet, http.MethodPost, "r", "p", map[string]string{"networkId": "n"}, body); code != http.StatusCreated {
		t.Fatalf("create subnet with the documented addressPool: %d %v", code, out)
	}
}
