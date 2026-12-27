package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Each step of taintsScenario plans, applies the saved plan and plans again.
// It checks the plan's action and its `taints` and `effective_taints` for the
// pool, the writes the apply sends, the pool's set on the platform after it,
// and that the next plan is empty and sends nothing.
type taintStep struct {
	label     string
	config    string // HCL for the pool after `node_count = 1`; "-" keeps the last
	action    string
	taints    string // the planned value as JSON, or "(unknown)"
	effective string
	writes    []string // one pattern per write, in order
	platform  []string
}

const (
	writtenTaints = `taints = [{ key = "dedicated", value = "cpu", effect = "NoSchedule" }]`
	writtenJSON   = `[{"effect":"NoSchedule","key":"dedicated","value":"cpu"}]`
	defaultTaints = `taints = [{ key = "accelerator", effect = "NoExecute" }, { key = "gpu", value = "reserved", effect = "NoSchedule" }]`
	defaultJSON   = `[{"effect":"NoExecute","key":"accelerator","value":null},{"effect":"NoSchedule","key":"gpu","value":"reserved"}]`
	unknownPlan   = "(unknown)"
	otherClient   = `{"nodePools":[{"id":"%s","taints":[{"key":"changed","effect":"NoSchedule"}]}]}`
)

type taintsScenario struct {
	t               *testing.T
	tr              *lifecycleTrace
	name, pool, ref string
	display, last   string
	count           int
	extra           string // more HCL in main.tf, after the cluster
}

func (s *taintsScenario) write(fields string) {
	s.t.Helper()
	s.last = fields
	line := fmt.Sprintf("node_count = %d", s.count)
	if fields != "" {
		line += ", " + fields
	}
	config := strings.Replace(poolMetadataConfig(s.name, s.display, map[string]string{s.pool: line}), mixedTypeRef, s.ref, 1)
	s.tr.c.write(formatHCL(config + s.extra))
}

// command runs terraform and returns its exit code and the writes it sent.
func (s *taintsScenario) command(args ...string) (int, []string) {
	s.t.Helper()
	s.tr.mu.Lock()
	s.tr.requests = nil
	s.tr.mu.Unlock()
	out, code := s.tr.c.runCode(args...)
	if code != 0 && (args[0] != "plan" || code != 2) {
		s.t.Fatalf("terraform %v exited %d:\n%s", args, code, out)
	}
	s.tr.mu.Lock()
	defer s.tr.mu.Unlock()
	var writes []string
	for _, line := range s.tr.requests {
		if method, _, _ := strings.Cut(line, " "); method == "POST" || method == "PATCH" || method == "DELETE" {
			writes = append(writes, line)
		}
	}
	return code, writes
}

// plannedPool is the cluster's planned action and the pool's two taint fields.
func (s *taintsScenario) plannedPool() (action, taints, effective string) {
	s.t.Helper()
	action, fields := s.plannedFields("taints", "effective_taints")
	return action, fields[0], fields[1]
}

// plannedField is one of the pool's planned fields as JSON, or "(unknown)".
func (s *taintsScenario) plannedField(name string) string {
	s.t.Helper()
	_, fields := s.plannedFields(name)
	return fields[0]
}

func (s *taintsScenario) plannedFields(names ...string) (action string, fields []string) {
	s.t.Helper()
	out, code := s.tr.c.runCode("show", "-json", "taints.tfplan")
	if code != 0 {
		s.t.Fatalf("show exited %d:\n%s", code, out)
	}
	var plan struct {
		Changes []struct {
			Address string
			Change  struct {
				Actions []string
				After   struct {
					NodePool map[string]map[string]json.RawMessage `json:"node_pool"`
				}
				Unknown struct {
					NodePool map[string]map[string]json.RawMessage `json:"node_pool"`
				} `json:"after_unknown"`
			}
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		s.t.Fatal(err)
	}
	for _, rc := range plan.Changes {
		if rc.Address != clusterAddr {
			continue
		}
		field := func(name string) string {
			if string(rc.Change.Unknown.NodePool[s.pool][name]) == "true" {
				return unknownPlan
			}
			if raw, ok := rc.Change.After.NodePool[s.pool][name]; ok {
				return string(raw)
			}
			return "null"
		}
		for _, name := range names {
			fields = append(fields, field(name))
		}
		return strings.Join(rc.Change.Actions, ","), fields
	}
	s.t.Fatalf("the plan has no change for %s:\n%s", clusterAddr, out)
	return "", nil
}

func (s *taintsScenario) platform() []string {
	s.t.Helper()
	pools, err := platformPools(s.name)
	if err != nil {
		s.t.Fatal(err)
	}
	return pools[s.pool].taints()
}

func (s *taintsScenario) step(st taintStep) {
	s.t.Helper()
	if st.config == "-" {
		s.write(s.last)
	} else {
		s.write(st.config)
	}
	if code, writes := s.command("plan", "-detailed-exitcode", "-out=taints.tfplan"); len(writes) != 0 || (code == 0) != (st.action == "no-op") {
		s.t.Fatalf("%s: plan exited %d and sent %v", st.label, code, writes)
	}
	action, taints, effective := s.plannedPool()
	if action != st.action || taints != st.taints || effective != st.effective {
		s.t.Errorf("%s: planned %s with taints %s and effective_taints %s, want %s, %s and %s",
			st.label, action, taints, effective, st.action, st.taints, st.effective)
	}
	_, writes := s.command("apply", "taints.tfplan")
	if len(writes) != len(st.writes) {
		s.t.Errorf("%s: the apply sent %d writes, want %d:\n%s", st.label, len(writes), len(st.writes), strings.Join(writes, "\n"))
	}
	for i, pattern := range st.writes {
		if i < len(writes) && !regexp.MustCompile(pattern).MatchString(writes[i]) {
			s.t.Errorf("%s: write %d is\n%s\nwant one matching\n%s", st.label, i, writes[i], pattern)
		}
	}
	if got := s.platform(); !slices.Equal(got, st.platform) {
		s.t.Errorf("%s: the platform's pool has taints %v, want %v", st.label, got, st.platform)
	}
	if code, writes := s.command("plan", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
		s.t.Errorf("%s: the next plan exited %d and sent %v, want an empty plan", st.label, code, writes)
	}
}

// changedElsewhere sets the pool's taints as another client would.
func (s *taintsScenario) changedElsewhere() {
	s.t.Helper()
	if err := changePoolMetadataOutOfBand(s.name, fmt.Sprintf(otherClient, s.pool)); err != nil {
		s.t.Fatal(err)
	}
}

// createBody matches a create whose pool entry is exactly entry.
func createBody(pool, entry string) string {
	return `^POST \S+/compute/clusters -> 201 \{.*"nodePools":\[\{"id":"control-plane","nodeCount":1\},` +
		regexp.QuoteMeta(`{"id":"`+pool+`","nodeCount":1`+entry+`}`) + `\],`
}

// patchBody matches a PATCH of the cluster with exactly body.
func patchBody(name, status, body string) string {
	return `^PATCH \S+/compute/clusters/` + regexp.QuoteMeta(name) + ` -> ` + status + ` ` + regexp.QuoteMeta(body) + `$`
}

func taintsPatch(name, pool, taints string) string {
	return patchBody(name, "202", `{"nodePools":[{"id":"`+pool+`","taints":`+taints+`}]}`)
}

// The pool's taints as the configuration writes them: a pool that never
// wrote them sends nothing and plans nothing, removing written taints clears
// them with one PATCH, `[]` clears them and releasing it sends nothing,
// writing the ClusterType's defaults sends nothing and removing them clears
// them, import leaves `taints` null, and another client's change is drift only
// for a written set. `effective_taints` is known at plan except where the
// configuration's own value is unknown or nothing is observable yet.
func TestAccCluster_PoolTaintsOwnership(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it reads each pool's taints back from the fake and changes them as another client")
	// cpu-workers on the mixed type has no ClusterType taints, and
	// accWorkerPool on the GPU training type's head has two. Both are pinned
	// to a version, so a create plans the sets from its catalog.
	cases := map[string]struct {
		defaults bool
		run      func(*taintsScenario)
	}{
		"omitted":           {false, taintsOmitted},
		"remove-written":    {false, taintsRemoveWritten},
		"explicit-empty":    {false, taintsExplicitEmpty},
		"create-empty":      {true, taintsCreateEmpty},
		"defaults":          {true, taintsDefaults},
		"import":            {true, taintsImport},
		"drift-written":     {false, taintsDriftWritten},
		"drift-unwritten":   {true, taintsDriftUnwritten},
		"unknown-on-create": {false, taintsUnknownOnCreate},
		"empty-value":       {false, taintsEmptyValue},
	}
	for _, label := range slices.Sorted(maps.Keys(cases)) {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			name := "acc-taints-" + label
			s := &taintsScenario{t: t, tr: newLifecycleTrace(t, name), name: name, pool: "cpu-workers", ref: mixedVersionRef, display: "acceptance", count: 1}
			if cases[label].defaults {
				s.pool, s.ref = accWorkerPool, headVersionRef
			}
			t.Cleanup(func() {
				if out, code := s.tr.c.runCode("destroy", "-auto-approve"); code != 0 {
					t.Errorf("destroy exited %d:\n%s", code, out)
				}
			})
			cases[label].run(s)
		})
	}
}

// A pool that never writes taints sends none and plans none, through a
// create, a refresh, a provider-only setting, a rename and a scale.
func taintsOmitted(s *taintsScenario) {
	s.step(taintStep{label: "create", config: "", action: "create", taints: "null", effective: unknownPlan,
		writes: []string{createBody(s.pool, "")}, platform: []string{}})
	if code, writes := s.command("plan", "-refresh-only", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
		s.t.Errorf("refresh-only plan exited %d and sent %v", code, writes)
	}
	// A setting the platform never sees, through an override file.
	writeFile(s.t, filepath.Join(s.tr.c.dir, "override.tf"), formatHCL(fmt.Sprintf("resource %q \"test\" {\n  on_destroy_busy = \"wait\"\n}\n", clusterType)))
	s.step(taintStep{label: "provider setting", config: "-", action: "update", taints: "null", effective: "null", platform: []string{}})
	s.display = "renamed"
	s.step(taintStep{label: "rename", config: "", action: "update", taints: "null", effective: "null",
		writes: []string{patchBody(s.name, "200", `{"displayName":"renamed"}`)}, platform: []string{}})
	s.count = 2
	s.step(taintStep{label: "scale", config: "", action: "update", taints: "null", effective: "null",
		writes:   []string{`^POST \S+/clusters/` + s.name + `/scale -> 200 ` + regexp.QuoteMeta(`{"nodePools":[{"id":"`+s.pool+`","nodeCount":2}]}`) + `$`},
		platform: []string{}})
}

// Written taints removed from the configuration are cleared by one PATCH
// that sends only them, and the pool's labels stay.
func taintsRemoveWritten(s *taintsScenario) {
	s.step(taintStep{label: "create", config: "", action: "create", taints: "null", effective: unknownPlan,
		writes: []string{createBody(s.pool, "")}, platform: []string{}})
	s.step(taintStep{label: "write", config: writtenTaints, action: "update", taints: writtenJSON, effective: writtenJSON,
		writes: []string{taintsPatch(s.name, s.pool, writtenJSON)}, platform: []string{"dedicated=cpu:NoSchedule"}})
	s.step(taintStep{label: "write a label", config: `labels = { role = "cpu" }, ` + writtenTaints, action: "update", taints: writtenJSON, effective: writtenJSON,
		writes: []string{patchBody(s.name, "202", `{"nodePools":[{"id":"`+s.pool+`","labels":{"role":"cpu"}}]}`)}, platform: []string{"dedicated=cpu:NoSchedule"}})
	s.step(taintStep{label: "remove", config: "", action: "update", taints: "null", effective: "null",
		writes: []string{taintsPatch(s.name, s.pool, "[]")}, platform: []string{}})
	if pools, err := platformPools(s.name); err != nil || pools[s.pool].Labels["role"] != "cpu" {
		s.t.Errorf("removing labels changed them on the platform: %v %v", pools, err)
	}
}

// `taints = []` clears a set, releasing it sends nothing, and another
// client's change after that is no longer drift.
func taintsExplicitEmpty(s *taintsScenario) {
	s.step(taintStep{label: "create written", config: writtenTaints, action: "create", taints: writtenJSON, effective: writtenJSON,
		writes: []string{createBody(s.pool, `,"taints":`+writtenJSON)}, platform: []string{"dedicated=cpu:NoSchedule"}})
	s.step(taintStep{label: "write []", config: "taints = []", action: "update", taints: "[]", effective: "null",
		writes: []string{taintsPatch(s.name, s.pool, "[]")}, platform: []string{}})
	s.step(taintStep{label: "release []", config: "", action: "update", taints: "null", effective: "null", platform: []string{}})
	s.changedElsewhere()
	s.step(taintStep{label: "changed elsewhere", config: "-", action: "no-op", taints: "null",
		effective: `[{"effect":"NoSchedule","key":"changed","value":null}]`, platform: []string{"changed:NoSchedule"}})
}

// `taints = []` at create sends an empty set, which drops the ClusterType's
// defaults.
func taintsCreateEmpty(s *taintsScenario) {
	s.step(taintStep{label: "create []", config: "taints = []", action: "create", taints: "[]", effective: "null",
		writes: []string{createBody(s.pool, `,"taints":[]`)}, platform: []string{}})
}

// The ClusterType's defaults: left out at create they are planned from the
// catalog, writing the same set sends nothing, and removing it clears them.
func taintsDefaults(s *taintsScenario) {
	defaults := []string{"accelerator:NoExecute", "gpu=reserved:NoSchedule"}
	s.step(taintStep{label: "create", config: "", action: "create", taints: "null", effective: defaultJSON,
		writes: []string{createBody(s.pool, "")}, platform: defaults})
	s.step(taintStep{label: "write the defaults", config: defaultTaints, action: "update", taints: defaultJSON, effective: defaultJSON, platform: defaults})
	s.step(taintStep{label: "remove them", config: "", action: "update", taints: "null", effective: "null",
		writes: []string{taintsPatch(s.name, s.pool, "[]")}, platform: []string{}})
}

// An imported pool's taints go to `effective_taints`, so a configuration
// without `taints` plans nothing and clears nothing.
func taintsImport(s *taintsScenario) {
	// Import records the cluster_type the cluster reports, which names no
	// version, so the configuration names none either.
	s.ref = clusterTypeRef
	s.write("")
	s.command("apply", "-auto-approve")
	s.command("state", "rm", clusterAddr)
	s.command("import", clusterAddr, accRegion+"/"+accProject+"/"+s.name)
	s.step(taintStep{label: "after import", config: "-", action: "no-op", taints: "null", effective: defaultJSON,
		platform: []string{"accelerator:NoExecute", "gpu=reserved:NoSchedule"}})
}

// Another client's change to a written set is drift, and the apply puts the
// written set back.
func taintsDriftWritten(s *taintsScenario) {
	s.step(taintStep{label: "create written", config: writtenTaints, action: "create", taints: writtenJSON, effective: writtenJSON,
		writes: []string{createBody(s.pool, `,"taints":`+writtenJSON)}, platform: []string{"dedicated=cpu:NoSchedule"}})
	s.changedElsewhere()
	if code, _ := s.command("plan", "-refresh-only", "-detailed-exitcode"); code != 2 {
		s.t.Errorf("refresh-only plan exited %d, want 2 for the change", code)
	}
	s.step(taintStep{label: "put back", config: "-", action: "update", taints: writtenJSON, effective: writtenJSON,
		writes: []string{taintsPatch(s.name, s.pool, writtenJSON)}, platform: []string{"dedicated=cpu:NoSchedule"}})
}

// Another client's change to a pool that never wrote taints shows in a
// refresh-only plan and plans nothing.
func taintsDriftUnwritten(s *taintsScenario) {
	s.step(taintStep{label: "create", config: "", action: "create", taints: "null", effective: defaultJSON,
		writes: []string{createBody(s.pool, "")}, platform: []string{"accelerator:NoExecute", "gpu=reserved:NoSchedule"}})
	s.changedElsewhere()
	if code, _ := s.command("plan", "-refresh-only", "-detailed-exitcode"); code != 2 {
		s.t.Errorf("refresh-only plan exited %d, want 2 for the change", code)
	}
	s.step(taintStep{label: "changed elsewhere", config: "-", action: "no-op", taints: "null",
		effective: `[{"effect":"NoSchedule","key":"changed","value":null}]`, platform: []string{"changed:NoSchedule"}})
}

// A taint value that is unknown at plan leaves `effective_taints` unknown.
func taintsUnknownOnCreate(s *taintsScenario) {
	s.extra = "\nresource \"terraform_data\" \"seed\" {\n  input = \"cpu\"\n}\n"
	s.step(taintStep{label: "create", config: `taints = [{ key = "dedicated", value = terraform_data.seed.output, effect = "NoSchedule" }]`,
		action: "create", taints: `[{"effect":"NoSchedule","key":"dedicated"}]`, effective: unknownPlan,
		writes: []string{createBody(s.pool, `,"taints":`+writtenJSON)}, platform: []string{"dedicated=cpu:NoSchedule"}})
}

// A taint another client wrote with an empty value is the taint the
// configuration writes without one. Writing that set sends nothing, and the
// plans after it are empty.
func taintsEmptyValue(s *taintsScenario) {
	const valueless = `[{"effect":"NoSchedule","key":"dedicated","value":null}]`
	s.step(taintStep{label: "create", config: "", action: "create", taints: "null", effective: unknownPlan,
		writes: []string{createBody(s.pool, "")}, platform: []string{}})
	if err := changePoolMetadataOutOfBand(s.name, `{"nodePools":[{"id":"`+s.pool+`","taints":[{"key":"dedicated","value":"","effect":"NoSchedule"}]}]}`); err != nil {
		s.t.Fatal(err)
	}
	s.step(taintStep{label: "write it without a value", config: `taints = [{ key = "dedicated", effect = "NoSchedule" }]`, action: "update",
		taints: valueless, effective: valueless, platform: []string{"dedicated=:NoSchedule"}})
}
