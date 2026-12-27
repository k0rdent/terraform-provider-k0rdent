package provider

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var makefileAssignment = regexp.MustCompile(`(?m)^(?:override[ \t]+|export[ \t]+)*(PROVIDER_NAME|NAMESPACE)[ \t]*(::=|:=|\?=|\+=|=|!=)[ \t]*`)

const printMakefileNames = `
.PHONY: print-provider-identity
print-provider-identity:
	@printf '%s\n' "$(PROVIDER_NAME)" "$(NAMESPACE)"
`

func checkMakefile(makefile string) error {
	assignments := map[string]int{}
	for _, match := range makefileAssignment.FindAllStringSubmatch(makefile, -1) {
		variable, operator := match[1], match[2]
		if operator != "?=" {
			return fmt.Errorf("Makefile %s uses %s, want exactly one literal ?= assignment", variable, operator)
		}
		assignments[variable]++
		if assignments[variable] > 1 {
			return fmt.Errorf("Makefile %s has %d assignments, want exactly one literal ?= assignment", variable, assignments[variable])
		}
	}
	values, err := evaluateMakefileNames(makefile)
	if err != nil {
		return err
	}
	for i, check := range []struct{ variable, want, constant string }{
		{"PROVIDER_NAME", ProviderTypeName, "ProviderTypeName"},
		{"NAMESPACE", RegistryNamespace, "RegistryNamespace"},
	} {
		if got := values[i]; got != check.want {
			return fmt.Errorf("Makefile %s = %q, want %q from %s", check.variable, got, check.want, check.constant)
		}
	}
	return nil
}

func evaluateMakefileNames(makefile string) ([]string, error) {
	cmd := exec.Command("make", "-s", "-f", "-", "print-provider-identity")
	cmd.Stdin = strings.NewReader(makefile + printMakefileNames)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(value string) bool {
		name, _, _ := strings.Cut(value, "=")
		return name == "PROVIDER_NAME" || name == "NAMESPACE" || name == "MAKEFLAGS"
	})
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("evaluate Makefile names: %w: %s", err, out)
	}
	values := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(values) != 2 {
		return nil, fmt.Errorf("evaluate Makefile names: got %d values, want 2", len(values))
	}
	return values, nil
}

// The naming decision is settled: this provider claims
// registry.terraform.io/k0rdent/k0rdent. The address is permanent at first
// publish, so it is pinned here.
func TestRegistryAddressIsTheSettledPublishAddress(t *testing.T) {
	t.Parallel()

	const want = "registry.terraform.io/k0rdent/k0rdent"
	if got := RegistryAddress(); got != want {
		t.Fatalf("RegistryAddress() = %q, want %q; this address is permanent at first publish", got, want)
	}
}

func TestCheckMakefile(t *testing.T) {
	valid := "PROVIDER_NAME ?= " + ProviderTypeName + "\nNAMESPACE ?= " + RegistryNamespace + "\n"
	for name, tt := range map[string]struct {
		makefile string
		want     string
	}{
		"matching names": {makefile: valid},
		"provider mismatch": {
			makefile: strings.Replace(valid, "PROVIDER_NAME ?= "+ProviderTypeName, "PROVIDER_NAME ?= wrong", 1),
			want:     `Makefile PROVIDER_NAME = "wrong", want "` + ProviderTypeName + `" from ProviderTypeName`,
		},
		"namespace mismatch": {
			makefile: strings.Replace(valid, "NAMESPACE ?= "+RegistryNamespace, "NAMESPACE ?= wrong", 1),
			want:     `Makefile NAMESPACE = "wrong", want "` + RegistryNamespace + `" from RegistryNamespace`,
		},
		"missing namespace": {
			makefile: "PROVIDER_NAME ?= " + ProviderTypeName + "\n",
			want:     `Makefile NAMESPACE = "", want "` + RegistryNamespace + `" from RegistryNamespace`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkMakefile(tt.makefile)
			if tt.want == "" && err != nil {
				t.Fatalf("matching Makefile rejected: %v", err)
			}
			if tt.want != "" && (err == nil || err.Error() != tt.want) {
				t.Errorf("checkMakefile error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestReviewMakefileRejectsOtherAndDuplicateAssignments(t *testing.T) {
	valid := "PROVIDER_NAME ?= " + ProviderTypeName + "\nNAMESPACE ?= " + RegistryNamespace + "\n"
	for name, extra := range map[string]string{
		"provider simple assignment":            "PROVIDER_NAME := wrong\n",
		"provider simple assignment comment":    "PROVIDER_NAME := wrong # pinned\n",
		"provider exported simple assignment":   "export PROVIDER_NAME := wrong\n",
		"provider tab before simple assignment": "PROVIDER_NAME\t:= wrong\n",
		"provider ordinary assignment":          "PROVIDER_NAME = wrong\n",
		"provider duplicate":                    "PROVIDER_NAME ?= " + ProviderTypeName + "\n",
		"namespace simple assignment":           "NAMESPACE := wrong\n",
		"namespace duplicate":                   "NAMESPACE ?= " + RegistryNamespace + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkMakefile(valid + extra); err == nil {
				t.Errorf("accepted additional assignment %q", extra)
			}
		})
	}
}

func TestMakefileNamesMatchProvider(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkMakefile(string(data)); err != nil {
		t.Error(err)
	}
}

func TestMakefileNamesMatchProviderOutsideGitCheckout(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "Makefile"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(directory)
	if err := checkMakefile(string(data)); err != nil {
		t.Error(err)
	}
}

func TestTestingGuideOmitsRemovedNameAudit(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "TESTING.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "the name audit listing files") {
		t.Error("TESTING.md still describes the removed name audit")
	}
}
