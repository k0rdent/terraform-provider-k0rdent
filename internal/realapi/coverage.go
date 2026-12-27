package realapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const managedResourceFloor = "ci/real-api/required-managed-resources"

type stateModule struct {
	Resources []struct {
		Mode string `json:"mode"`
		Type string `json:"type"`
	} `json:"resources"`
	Children []stateModule `json:"child_modules"`
}

func (m stateModule) addManagedTypes(types map[string]struct{}) {
	for _, resource := range m.Resources {
		if resource.Mode == "managed" && strings.HasPrefix(resource.Type, resourceName("")) {
			types[resource.Type] = struct{}{}
		}
	}
	for _, child := range m.Children {
		child.addManagedTypes(types)
	}
}

func managedTypesFromState(state []byte) (map[string]struct{}, error) {
	var show struct {
		Values struct {
			Root stateModule `json:"root_module"`
		} `json:"values"`
	}
	if err := json.Unmarshal(state, &show); err != nil {
		return nil, fmt.Errorf("decode Terraform state for resource coverage: %w", err)
	}
	types := make(map[string]struct{})
	show.Values.Root.addManagedTypes(types)
	return types, nil
}

func (r *tfRun) managedTypes(dir string) (map[string]struct{}, error) {
	state, err := r.output(dir, "show", "-json")
	if err != nil {
		return nil, fmt.Errorf("read Terraform state for resource coverage: %w", err)
	}
	return managedTypesFromState(state)
}

func (h hashes) requireManagedResources(tree string, observed []string) error {
	if !h.managedCoverage {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(tree, managedResourceFloor)) //nolint:gosec // this tree's checked-in coverage requirement
	if err != nil {
		return fmt.Errorf("read required managed resources: %w", err)
	}
	required := strings.Fields(string(raw))
	if len(required) == 0 {
		return fmt.Errorf("%s lists no managed resources", managedResourceFloor)
	}
	var missing []string
	for _, name := range required {
		if !slices.Contains(observed, name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the kind run did not cover managed resources: %s", strings.Join(missing, ", "))
	}
	return nil
}
