package testmatrix

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const PipelineTestPrefix = "TestAccPipeline_"
const PipelineUpgradeTest = PipelineTestPrefix + "UpgradeFromPreviousRelease"
const PipelineEmptyStateRecoveryTest = PipelineTestPrefix + "RecoverFailedClusterFromEmptyState"

// PipelineSharedClusterTest repeats other cases' checks on one cluster, to find
// bugs early on hardware. The release runs those cases, so it leaves this out.
const PipelineSharedClusterTest = PipelineTestPrefix + "SharedCluster"

var pipelineRow = regexp.MustCompile("^[|][ \t]*([^|]+?)[ \t]*[|][ \t]*\x60(" + PipelineTestPrefix + "[[:alnum:]_]+)\x60[ \t]*[|]$")

// PipelineTests reads the acceptance cases in the workflow coverage table.
func PipelineTests(doc string) ([]string, error) {
	const header = "\n| Workflow step | Acceptance test |\n| --- | --- |\n"
	_, table, ok := strings.Cut(doc, header)
	if !ok {
		return nil, errors.New("TESTING.md is missing the pipeline workflow coverage table")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	var names []string
	for line := range strings.SplitSeq(table, "\n") {
		match := pipelineRow.FindStringSubmatch(line)
		if match == nil || strings.TrimSpace(match[1]) == "" {
			return nil, fmt.Errorf("TESTING.md's pipeline workflow row needs a step and a named acceptance test: %s", line)
		}
		names = append(names, match[2])
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
