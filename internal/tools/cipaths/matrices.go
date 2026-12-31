package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"go.yaml.in/yaml/v3"
)

type matrixLeg map[string]any

const pullRequestTerraform = "1.17.3"
const terraformAxis = "terraform"

var pullRequestLegs = map[string]matrixLeg{
	"testacc":          {terraformAxis: pullRequestTerraform},
	"testacc-opentofu": {"tofu": "1.13.13"},
	"cbd-recovery":     {terraformAxis: pullRequestTerraform},
	"upgrade":          {terraformAxis: pullRequestTerraform},
	formalJob:          {"seed": 55},
}

func (s *selection) selectMatrices(root string) error {
	workflowPath := filepath.Join(".github", "workflows", "ci.yml")
	repo, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		return workflowReadError(root, workflowPath, err)
	}
	defer repo.Close()
	raw, err := repo.ReadFile(workflowPath)
	if err != nil {
		return workflowReadError(root, workflowPath, err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Strategy struct {
				Matrix map[string]yaml.Node
			}
		}
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		return err
	}

	s.Matrices = make(map[string][]matrixLeg)
	s.excluded = make(map[string][]matrixLeg)
	for id, job := range workflow.Jobs {
		if len(job.Strategy.Matrix) == 0 {
			continue
		}
		if err := s.selectJobMatrix(id, job.Strategy.Matrix); err != nil {
			return err
		}
	}
	return nil
}

func workflowReadError(root, path string, err error) error {
	if failure, ok := errors.AsType[*os.PathError](err); ok && (failure.Op == "open" || failure.Op == "openat") {
		return &os.PathError{Op: "open", Path: filepath.Join(root, path), Err: failure.Err}
	}
	return err
}

func (s *selection) selectJobMatrix(id string, matrix map[string]yaml.Node) error {
	legs, err := staticLegs(matrix)
	if err != nil {
		return fmt.Errorf("%s matrix: %w", id, err)
	}
	want, narrowed := pullRequestLegs[id]
	exclude, hasExclude := matrix["exclude"]
	expression := "${{ fromJSON(needs.changes.outputs.exclude)['" + id + "'] }}"
	if hasExclude != narrowed || hasExclude && exclude.Value != expression {
		return fmt.Errorf("%s matrix exclusions must come from the path selector", id)
	}
	if narrowed {
		s.excluded[id] = []matrixLeg{}
	}
	for _, leg := range legs {
		version := leg
		if id == "testacc" || id == "testacc-opentofu" {
			// PRs narrow the CLI versions but keep every shard of each.
			version = maps.Clone(leg)
			delete(version, "shard")
		}
		if narrowed && !s.Full && !maps.Equal(want, version) {
			s.excluded[id] = append(s.excluded[id], leg)
		} else if s.Jobs[id] {
			s.Matrices[id] = append(s.Matrices[id], leg)
		}
	}
	return nil
}

func staticLegs(matrix map[string]yaml.Node) ([]matrixLeg, error) {
	legs := []matrixLeg{{}}
	if include, ok := matrix["include"]; ok {
		if len(matrix) != 1 {
			return nil, fmt.Errorf("include must list complete legs")
		}
		err := include.Decode(&legs)
		return legs, err
	}
	for _, axis := range slices.Sorted(maps.Keys(matrix)) {
		if axis == "exclude" {
			continue
		}
		node := matrix[axis]
		var values []any
		if err := node.Decode(&values); err != nil {
			return nil, err
		}
		var expanded []matrixLeg
		for _, leg := range legs {
			for _, value := range values {
				next := maps.Clone(leg)
				next[axis] = value
				expanded = append(expanded, next)
			}
		}
		legs = expanded
	}
	return legs, nil
}
