package acceptance

import (
	"fmt"
	"testing"
)

func TestAccPipeline_SkipDestroyWhenNoClusterExists(t *testing.T) {
	t.Parallel()
	p := newGuidePipeline(t, "absent")
	defer p.verifyBackend()
	p.recordsNothing("adopt", fmt.Sprintf("There is no cluster %q", p.name))
	p.requireGone()
	p.requireCreates(0)
}
