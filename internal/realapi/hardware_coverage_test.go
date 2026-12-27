package realapi

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReleaseHardwareScope(t *testing.T) {
	t.Parallel()
	const tracked = "v1.3.0-rc.5"
	const store = "k0rdent_file_store"
	const subnet = "k0rdent_subnet"
	repo := newTree(t)
	record(t, repo, tracked, "PASS", Hashing, "subnet-cidr", "no-file-store")
	code, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, api string
		covered   []string
		steps     orderedSteps
		credit    bool
	}{
		{"matching", tracked, []string{store}, nil, true},
		{"union from runs", tracked, nil, nil, true},
		{"different API", "v1.3.0-rc.4", []string{store}, nil, false},
		{"missing API", "", []string{store}, nil, false},
		{"stale summary", tracked, []string{store, subnet}, nil, true},
		{"partial", tracked, []string{store}, orderedSteps{{"walkthroughs", "PASS"}}, false},
		{"complete", tracked, []string{store}, orderedSteps{{stepFakeDrift, "PASS"}, {"walkthroughs", "PASS"}}, true},
		{"failed walkthrough", tracked, []string{store}, orderedSteps{{"walkthroughs", "FAIL"}, {stepFakeDrift, "PASS"}}, false},
		{"skipped comparison", tracked, []string{store}, orderedSteps{{"walkthroughs", "PASS"}, {stepFakeDrift, "SKIP"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hwRecord(t, repo, HardwareRecord{
				Landscape: "lab-a", APIVersion: tt.api, Code: code, Steps: tt.steps, Covered: tt.covered,
				Runs: []HardwareRun{{ID: "test-run", Covered: []string{store}}},
			})
			out, err := verify(repo, true)
			missing := subnet
			if !tt.credit {
				missing = store + ", " + subnet
			}
			if strings.Contains(out, "covers this release:") != tt.credit || err == nil || err.Error() != "kind only, no hardware for: "+missing {
				t.Errorf("wrong hardware coverage for %s\n%s", tt.name, out)
			}
		})
	}
}

func TestHardwareCoverageMerge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id string
		steps    orderedSteps
		want     []string
	}{
		{"replace", "new", nil, []string{"a"}},
		{"retain", "old", nil, []string{"a", "b"}},
		{"legacy", "", nil, []string{"a", "c"}},
		{"failed", "old", orderedSteps{{"walkthroughs", "FAIL"}}, []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hardware.json")
			current := HardwareRecord{Landscape: "lab", APIVersion: "v1", Code: "code"}
			old := current
			old.Steps = tc.steps
			old.Covered = []string{"c"}
			if tc.id != "" {
				old.Runs = []HardwareRun{{ID: tc.id, Covered: []string{"b"}}}
			}
			if err := writeJSON(filepath.Dir(path), filepath.Base(path), old); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := mergeHardwareRecord(filepath.Dir(path), filepath.Base(path), current, HardwareRun{ID: "new", Covered: []string{"a"}}); err != nil {
					t.Fatal(err)
				}
			}
			var got HardwareRecord
			if err := readJSON(filepath.Dir(path), filepath.Base(path), &got); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Covered, tc.want) || len(got.Runs) != len(tc.want) {
				t.Fatalf("got %+v, want %v", got, tc.want)
			}
		})
	}
}

func TestHardwareStoredEvidence(t *testing.T) {
	t.Parallel()
	const version = "v1.3.0-rc.5"
	const store = "k0rdent_file_store"
	const subnet = "k0rdent_subnet"
	repo := newTree(t)
	record(t, repo, version, "PASS", Hashing, "subnet-cidr", "no-file-store")
	code, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, hwRecordFile)
	current := HardwareRecord{Landscape: "lab", APIVersion: version, Code: code}
	for _, tc := range []struct {
		name, fields, missing string
		want                  []string
		count                 int
	}{
		{"omitted steps", `"covered":["k0rdent_file_store"]`, subnet, []string{"group", store}, 2},
		{"empty steps", `"steps":{},"covered":["k0rdent_file_store"]`, store + ", " + subnet, []string{"group"}, 1},
		{"duplicate ID", `"runs":[{"id":"a","covered":["k0rdent_subnet"]},{"id":"a","covered":["k0rdent_file_store"]}]`, subnet, []string{"group", store}, 2},
		{"unnamed runs", `"runs":[{"covered":["other"]},{"covered":["k0rdent_file_store"]}]`, subnet, []string{"group", store, "other"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(t, path, `{"landscape":"lab","api_version":"`+version+`","code":"`+code+`",`+tc.fields+`}`)
			failsWith(t, "hardware credit", repo, true, "kind only, no hardware for: "+tc.missing)
			if err := mergeHardwareRecord(filepath.Dir(path), filepath.Base(path), current, HardwareRun{ID: "b", Covered: []string{"group"}}); err != nil {
				t.Fatal(err)
			}
			var got HardwareRecord
			if err := readJSON(filepath.Dir(path), filepath.Base(path), &got); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Covered, tc.want) || len(got.Runs) != tc.count {
				t.Errorf("got %+v, want %v", got, tc.want)
			}
		})
	}
}

func TestReleaseCreditsKindFileStoreWithoutHardwareStorage(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	const api = "v1.3.0-rc.5"
	steps := orderedSteps{{stepFakeDrift, "PASS"}, {"live", "PASS"}, {"real/destroy inventory", "PASS"},
		{"real/peering-destroy inventory", "PASS"}, {"real-walkthrough/look-destroy inventory", "PASS"}}
	if err := WriteRecord(repo, api, "", []string{"subnet-cidr", "no-hosts"}, steps,
		append(slices.Clone(testManagedResources), "k0rdent_file_store")); err != nil {
		t.Fatal(err)
	}
	code, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	hwRecord(t, repo, HardwareRecord{
		Landscape: "lab-a", APIVersion: api, Code: code,
		Covered: []string{"k0rdent_instance_group", "k0rdent_subnet", "k0rdent_vpc_peering"},
	})
	passes(t, "kind storage and the three hardware gaps", repo, true,
		"covers this release")
}
