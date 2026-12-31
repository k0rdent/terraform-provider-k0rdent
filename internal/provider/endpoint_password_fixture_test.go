package provider

import (
	"os"
	"regexp"
	"testing"
)

func TestEndpointPasswordFixturesAreGenerated(t *testing.T) {
	t.Parallel()

	literal := regexp.MustCompile(`(?m)^\s*(?:(?:const|var)\s+)?(?:password|secret)\s*(?::=|=)\s*["\x60]`)
	for _, path := range []string{"config_internal_test.go", "../acceptance/endpoint_password_test.go"} {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if count := len(literal.FindAllIndex(source, -1)); count != 0 {
			t.Errorf("%s has %d hard-coded endpoint secrets. Generate them when the tests run.", path, count)
		}
	}
}
