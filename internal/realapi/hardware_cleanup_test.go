package realapi

import (
	"regexp"
	"testing"
	"time"
)

// One delete can take as long as the example allows, so a retried destroy gets
// no less.
func TestCleanupRetryLastsAsLongAsADelete(t *testing.T) {
	example := readText("../../examples/walkthrough/full/main.tf")
	limits := regexp.MustCompile(`(?m)^ +delete = "([^"]+)"`).FindAllStringSubmatch(example, -1)
	if len(limits) == 0 {
		t.Fatal("the full example sets no delete timeout")
	}
	ctx, cancel := cleanupRetry(t.Context())
	defer cancel()
	deadline, _ := ctx.Deadline()
	for _, limit := range limits {
		allowed, err := time.ParseDuration(limit[1])
		if err != nil {
			t.Fatal(err)
		}
		if time.Until(deadline) < allowed-time.Minute {
			t.Errorf("a retried destroy gets %s, less than the %s one delete may take", time.Until(deadline).Round(time.Minute), allowed)
		}
	}
}
