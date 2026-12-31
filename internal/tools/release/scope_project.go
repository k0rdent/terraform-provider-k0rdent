package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

type scopeProjectRunner interface {
	Run(ctx context.Context, proofDir, binary string, out io.Writer, use func(string) error) error
}

func (d *hardwareReleaseDriver) prepareScopeProject(ctx context.Context, kind bool) error {
	if left := d.progress.Receipt.ProvenOnKind; len(left) != 0 {
		fmt.Fprintf(d.report, "No second project. The release takes these checks from the kind run of this tree and API version: %s.\n", strings.Join(left, ", "))
		return nil
	}
	if project := d.do[pipelineScopeProject]; project != "" {
		if project == d.do["K0RDENT_PROJECT"] {
			return fmt.Errorf("set %s to a second authorized project in the same region", pipelineScopeProject)
		}
		return nil
	}
	environment := maps.Clone(d.do)
	if kind {
		environment["K0RDENT_CLIENT_ID"] = environment["REAL_API_ORG_CLIENT_ID"]
		environment["K0RDENT_CLIENT_SECRET"] = environment["REAL_API_ORG_CLIENT_SECRET"]
		environment["K0RDENT_API_KEY"] = ""
	}
	project, err := realapi.PrepareScopeProject(ctx, environment)
	if err != nil {
		return fmt.Errorf("cannot provision the token-scope project: %w. Use an organization credential with organizations-admin and cross-project compute read access, or set %s to a second authorized project in the same region", err, pipelineScopeProject)
	}
	d.scopeProject = project
	return nil
}

// needsScopeProject is whether a case looks for a cluster in a second project.
func needsScopeProject(name string) bool {
	return name == testmatrix.PipelineNewClusterTest+"/"+testmatrix.SharedScopeProject ||
		slices.Contains(testmatrix.SecondProjectChecks(), name)
}

func (d *hardwareReleaseDriver) withScopeProject(ctx context.Context, step releaseStep, cases []string, kind bool, run func(*hardwareReleaseDriver) error) error {
	if d.scopeProject == nil || !slices.ContainsFunc(cases, needsScopeProject) {
		return run(d)
	}
	return d.scopeProject.Run(ctx, d.directory, d.binary(step.CLI), d.report, func(id string) error {
		child := *d
		child.do = maps.Clone(d.do)
		child.do[pipelineScopeProject] = id
		if kind {
			child.do["REAL_API_OTHER_PROJECT"] = id
		}
		return run(&child)
	})
}
