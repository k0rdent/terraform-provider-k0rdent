package fake

import (
	"os"
	"strings"
	"testing"
)

func TestSubnetCreatePoolReferenceMatchesDesign(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/design/fake-api-operations.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"`addressPool` requires a relative URI", "/networking/address-pools/", "/compute/address-pools/"} {
		if !strings.Contains(string(doc), value) {
			t.Errorf("the fake design omits %q for subnet create", value)
		}
	}
}
