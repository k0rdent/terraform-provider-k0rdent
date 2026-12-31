package formal

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The generated traces feed the protocol replays in internal/provider:
// scripts.json for TestClusterCreateModelReplay and lifecycle.json for
// TestClusterDestroyModelReplay and TestGroupScaleModelReplay.

var (
	dotEdge     = regexp.MustCompile(`^(-?\d+) -> (-?\d+) \[label="(\w+)"`)
	dotNode     = regexp.MustCompile(`^(-?\d+) \[label=("(?:[^"\\]|\\.)*")(.*)\];?$`)
	assignment  = regexp.MustCompile(`(?m)^/\\ `)
	recordField = regexp.MustCompile(`\s*(\w+) \|-> `)
)

type state map[string]any

type step struct{ action, node string }

// machine is a TLC state graph: each state's variables, its successors
// sorted by action then node, and the initial states sorted.
type machine struct {
	states  map[string]state
	edges   map[string][]step
	initial []string
}

func readGraph(path string) (machine, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return machine{}, err
	}
	m := machine{states: map[string]state{}, edges: map[string][]step{}}
	for _, line := range strings.Split(string(body), "\n") {
		if match := dotEdge.FindStringSubmatch(line); match != nil {
			m.edges[match[1]] = append(m.edges[match[1]], step{match[3], match[2]})
		}
		if match := dotNode.FindStringSubmatch(line); match != nil {
			if m.states[match[1]], err = decodeState(match[2]); err != nil {
				return machine{}, fmt.Errorf("%s: node %s: %w", path, match[1], err)
			}
			if strings.Contains(match[3], "style = filled") {
				m.initial = append(m.initial, match[1])
			}
		}
	}
	return m, m.normalise(path)
}

func (m machine) normalise(path string) error {
	if len(m.initial) == 0 {
		return fmt.Errorf("incomplete TLC graph: %s", path)
	}
	slices.Sort(m.initial)
	for node, links := range m.edges {
		if _, ok := m.states[node]; !ok {
			return fmt.Errorf("incomplete TLC graph: %s", path)
		}
		slices.SortFunc(links, func(a, b step) int { return cmp.Or(cmp.Compare(a.action, b.action), cmp.Compare(a.node, b.node)) })
		links = slices.Compact(links)
		for _, l := range links {
			if _, ok := m.states[l.node]; !ok {
				return fmt.Errorf("missing destination in TLC graph: %s", path)
			}
		}
		m.edges[node] = links
	}
	return nil
}

func decodeState(label string) (state, error) {
	var text string
	if err := json.Unmarshal([]byte(label), &text); err != nil {
		return nil, err
	}
	s := state{}
	for _, field := range assignment.Split(text, -1)[1:] {
		name, raw, ok := strings.Cut(strings.TrimSpace(field), " = ")
		if !ok {
			return nil, fmt.Errorf("unreadable assignment %q", field)
		}
		v, err := tlaValue(raw)
		if err != nil {
			return nil, err
		}
		s[name] = v
	}
	return s, nil
}

// tlaValue reads the TLA+ values the models use: flat records, sets of
// scalars, strings, numbers and booleans.
func tlaValue(raw string) (any, error) {
	raw = strings.TrimSpace(raw)
	switch {
	case strings.HasPrefix(raw, "["):
		return tlaRecord(raw)
	case strings.HasPrefix(raw, "{"):
		raw = "[" + raw[1:len(raw)-1] + "]"
	case raw == "TRUE":
		return true, nil
	case raw == "FALSE":
		return false, nil
	}
	var v any
	err := json.Unmarshal([]byte(raw), &v)
	return v, err
}

func tlaRecord(raw string) (map[string]any, error) {
	matches := recordField.FindAllStringSubmatchIndex(raw, -1)
	out := map[string]any{}
	for i, m := range matches {
		end := len(raw) - 1
		if i+1 < len(matches) {
			end = matches[i+1][0]
		}
		v, err := tlaValue(strings.TrimRight(strings.TrimSpace(raw[m[1]:end]), ","))
		if err != nil {
			return nil, err
		}
		out[raw[m[2]:m[3]]] = v
	}
	return out, nil
}

func field(s map[string]any, path ...string) any {
	var v any = s
	for _, key := range path {
		record, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = record[key]
	}
	return v
}

func number(s map[string]any, path ...string) int {
	if f, ok := field(s, path...).(float64); ok {
		return int(f)
	}
	return 0
}

func text(s map[string]any, path ...string) string {
	if v, ok := field(s, path...).(string); ok {
		return v
	}
	return ""
}

func point(action string, s state) map[string]any {
	out := map[string]any{"action": action}
	for k, v := range s {
		out[k] = v
	}
	return out
}

func pick[T any](rng *rand.Rand, items []T) T {
	return items[rng.IntN(len(items))]
}

// TestReplayScripts has TLC dump the state graphs, draws the replay traces
// from them into FORMAL_OUT, and replays them through the provider against
// the fake. FORMAL_SEED picks the draw (formalSeed). FORMAL_ROUNDS draws
// that many create traces per pattern and mixed retry cases, 1 by default.
func TestReplayScripts(t *testing.T) {
	seed, seedErr := formalSeed()
	if seedErr != nil {
		t.Fatal(seedErr)
	}
	c := newTLC(t)
	rounds := envNumber(t, "FORMAL_ROUNDS", 1)
	if rounds < 1 {
		t.Fatal("FORMAL_ROUNDS must be at least 1")
	}
	// The replay driver starts at apply. TestModels covers plan diagnostics.
	applyOnly := func(cfg string) string {
		return strings.Replace(cfg, "CheckPlans = TRUE", "CheckPlans = FALSE", 1)
	}
	graphs := map[string]string{
		"ClusterCreate":  applyOnly(config(t, createModel)),
		"replay":         strings.Replace(applyOnly(createVariant(t, "none", "FALSE", "TRUE")), "PROPERTY NextApplyConverges", "", 1),
		"ClusterDestroy": config(t, destroyModel),
		"PoolScale":      config(t, poolModel),
	}
	machines := map[string]machine{}
	for name, cfg := range graphs {
		model := name
		if name == "replay" {
			model = createModel
		}
		dot := filepath.Join(c.out, name+".dot")
		if exit, _ := c.run(t, name+"-graph", model, cfg, "-fp", "0", "-dump", "dot,actionlabels", dot); exit != 0 {
			t.Fatalf("TLC could not dump %s: exit %d", name, exit)
		}
		m, err := readGraph(dot)
		if err != nil {
			t.Fatal(err)
		}
		machines[name] = m
	}
	create, err := createCases(machines["ClusterCreate"], machines["replay"], seed, int(rounds))
	if err != nil {
		t.Fatal(err)
	}
	writeCases(t, filepath.Join(c.out, "scripts.json"), seed, create)
	lifecycle, err := lifecycleCases(machines["ClusterDestroy"], machines["PoolScale"], seed)
	if err != nil {
		t.Fatal(err)
	}
	writeCases(t, filepath.Join(c.out, "lifecycle.json"), seed, lifecycle)
	t.Logf("seed %d: %d create cases, %d lifecycle cases in %s", seed, len(create), len(lifecycle), c.out)
	replay(t, c.out, seed)
}

func envNumber(t *testing.T, name string, fallback uint64) uint64 {
	t.Helper()
	s := os.Getenv(name)
	if s == "" {
		return fallback
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return n
}

func writeCases(t *testing.T, path string, seed uint64, cases []map[string]any) {
	t.Helper()
	body, err := json.MarshalIndent(map[string]any{"seed": seed, "cases": cases}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func distinctStep(action string, before, after state) string {
	switch action {
	case "Reapply", "ReapplyTakeover", "PlanReplacement":
		if number(after, "plan", "pools") != number(before, "plan", "pools") {
			return action + "OtherPools"
		}
	case "CheckScale":
		if number(after, "readbackUID") != number(after, "remote", "uid") {
			return "OtherScaleRead"
		}
	case "StopTakeover":
		if text(before, "phase") == "scale-wire" && text(after, "remote", "state") == "updating" {
			return "StopWithTheScaleLanded"
		}
	case "LoseAnswer":
		switch {
		case number(after, "remote", "uid") > number(before, "remote", "uid"):
			return "LostAdmission"
		case number(after, "outstanding") > number(before, "outstanding"):
			return "Queue"
		}
		return "Drop"
	case "DeliverLate":
		if number(before, "remote", "uid") < number(after, "remote", "uid") {
			return "Deliver"
		}
		return "Expire"
	case "PlatformProgress":
		if text(before, "remote", "state") == "updating" && text(after, "remote", "state") == "active" {
			if number(after, "remote", "pools") == number(before, "remote", "target") {
				return "scaled"
			}
			return "scale-refused"
		}
		return text(after, "remote", "state")
	case "ReadbackIdentity":
		switch number(after, "readbackUID") {
		case number(after, "remote", "uid"):
			return "MatchingReadback"
		case 3: // ClusterCreate.OtherUID
			return "OtherReadback"
		case 4: // ClusterCreate.Gone
			return "GoneReadback"
		case 5: // ClusterCreate.Forbidden
			return "ForbiddenReadback"
		}
	}
	return action
}

// Each create apply without a held UID starts with LookupFirst, the read
// before its first POST: 404 sends, the create token claims, anything else
// refuses. replaces is the next apply after a failed create. A hard stop at the start comes before that read. claimPattern is a
// POST the original create beats, answered 409 and claimed by its lookup.
const (
	confirmPattern = "ObserveReady MatchingReadback ConfirmReady"
	activePattern  = "active " + confirmPattern
	first          = "LookupFirst "
	createPattern  = "Send Receive"
	claimPattern   = "Send Deliver Receive Lookup"
	dropPattern    = "Send Drop Lookup"
	hardStop       = "KillRunner Reapply " + first
	heldStop       = "KeepInterrupted Reapply"

	replaces = "PlanReplacement ReplaceFailed " + first + createPattern

	// createSends matches ClusterCreate.Attempts. An apply can resend a create
	// once if its response may have been lost.
	createSends = 2

	// differs starts the takeover sequence for a mismatched worker count. The
	// provider reads the cluster, resizes the pool, and reads it again before
	// saving a row.
	differs     = "ObserveReady MatchingReadback BeginScale "
	sendScale   = "CheckScale SendScale "
	scaleOpen   = differs + sendScale
	scaleEnds   = "scaled FinishScale MatchingReadback ConfirmReady"
	otherPools  = "ReapplyOtherPools " + first
	lostRunner  = first + createPattern + " KillRunner active "
	takeAgain   = " ReapplyTakeover " + first
	takeAgainAs = " ReapplyTakeoverOtherPools " + first
)

type family struct {
	name     string
	variants []string
}

// The action patterns name the fault injection points the protocol harness
// can drive. The graph supplies every successor and every expected state.
func coreFamilies() []family {
	// An apply sends a create at most createSends times. If every response is
	// lost, the apply fails and the next apply tries the remaining sends.
	lost := func(prefix string, counts ...int) []string {
		var out []string
		for _, n := range counts {
			pattern := first
			for ; n >= createSends; n -= createSends {
				pattern += strings.Repeat(dropPattern+" ", createSends) + "Reapply " + first
			}
			out = append(out, pattern+strings.Repeat(dropPattern+" ", n)+prefix)
		}
		return out
	}
	return []family{
		{"create", []string{first + createPattern + " " + activePattern}},
		{"new-after-wire-stop", []string{first + "Send KillRunner Expire Reapply " + first + createPattern + " " + activePattern}},
		// The original create lands while no runner is there: the next apply's
		// first read claims it and sends no create. One that lands after that
		// read finds the next create's POST answered 409 and claims it then.
		{"delivered-after-exit", []string{first + "Send KillRunner Deliver Reapply " + first + activePattern,
			first + "Send " + hardStop + claimPattern + " " + activePattern}},
		{"original-arrives-too-late", []string{first + "Send " + hardStop + createPattern + " Expire " + activePattern}},
		{"admitted-before-exit", []string{first + createPattern + " " + hardStop + activePattern,
			first + createPattern + " KillRunner active Reapply " + first + confirmPattern}},
		{"takeover-scale", []string{
			first + createPattern + " KillRunner " + otherPools + "active " + scaleOpen + scaleEnds,
			lostRunner + otherPools + scaleOpen + scaleEnds,
			first + "Send KillRunner Deliver " + otherPools + "active " + scaleOpen + scaleEnds,
		}},
		// An earlier create succeeds between this apply's lookup and its create
		// request. The platform returns 409 to the second request.
		{"takeover-after-conflict", []string{
			first + "Send KillRunner " + otherPools + claimPattern + " active " + scaleOpen + scaleEnds,
			first + dropPattern + " Send KillRunner " + otherPools + claimPattern + " active " + scaleOpen + scaleEnds,
			first + "Send " + hardStop + claimPattern + " StopTakeover" + takeAgain + activePattern,
		}},
		// A takeover stopped at each step, then the next plain apply.
		{"takeover-stop", []string{
			first + createPattern + " " + hardStop + "StopTakeover" + takeAgain + activePattern,
			first + createPattern + " KillRunner " + otherPools + "StopTakeover active" + takeAgain + scaleOpen + scaleEnds,
			lostRunner + "Reapply " + first + "ObserveReady StopTakeover" + takeAgain + confirmPattern,
			lostRunner + otherPools + "ObserveReady StopTakeover" + takeAgain + scaleOpen + scaleEnds,
			lostRunner + otherPools + differs + "StopTakeover" + takeAgain + scaleOpen + scaleEnds,
			lostRunner + otherPools + differs + "CheckScale StopTakeover" + takeAgain + scaleOpen + scaleEnds,
			lostRunner + otherPools + differs + "CheckScale StopWithTheScaleLanded" + takeAgain + "scaled " + confirmPattern,
			lostRunner + otherPools + scaleOpen + "StopTakeover scaled" + takeAgain + confirmPattern,
			lostRunner + otherPools + scaleOpen + "StopTakeover scaled" + takeAgainAs + scaleOpen + scaleEnds,
		}},
		{"takeover-scale-refused", []string{lostRunner + otherPools + scaleOpen + "scale-refused FinishScale"}},
		{"takeover-other-identity", []string{
			lostRunner + otherPools + differs + "OtherScaleRead",
			lostRunner + "Reapply " + first + "ObserveReady OtherReadback RejectReadback",
			lostRunner + otherPools + scaleOpen + "scaled FinishScale OtherReadback RejectReadback",
		}},
		{"takeover-refused-readback", []string{
			lostRunner + "Reapply " + first + "ObserveReady GoneReadback RejectReadback",
			lostRunner + "Reapply " + first + "ObserveReady ForbiddenReadback RejectReadback",
		}},
		// The platform accepts the earlier create after this apply loses its own create
		// response.
		{"late-create-other-pools", []string{
			first + "Send KillRunner " + otherPools + "Send Drop Deliver Lookup active " + scaleOpen + scaleEnds,
			first + "Send KillRunner " + otherPools + dropPattern + " " + claimPattern + " active " + scaleOpen + scaleEnds,
		}},
		{"graceful-stop", []string{first + createPattern + " " + heldStop + " " + activePattern,
			first + createPattern + " KeepInterrupted active Reapply " + confirmPattern}},
		{"cancel-during-reapply", []string{first + createPattern + " " + heldStop + " CancelOperation cancelled RecordFailure " + replaces + " " + activePattern}},
		{"cancel-before-reapply", []string{first + createPattern + " KeepInterrupted CancelOperation cancelled " + replaces + " " + activePattern}},
		// Between planning the replacement and deleting the cluster, the cluster
		// recovers or another tool reuses its ID.
		{"replacement-overtaken", []string{
			first + createPattern + " KeepInterrupted CancelOperation cancelled PlanReplacement RepairFailed ReplaceFailed ReapplyOvertaken " + confirmPattern,
			first + createPattern + " KeepInterrupted CancelOperation cancelled PlanReplacement ReuseTaintedID ReplaceFailed ReapplyOvertaken LookupFirst",
		}},
		{"completion-wins", []string{first + createPattern + " " + heldStop + " CancelOperation " + activePattern,
			first + createPattern + " KeepInterrupted CancelOperation active Reapply " + confirmPattern}},
		{"response-lost", lost("Send LostAdmission Lookup "+activePattern, 0, 1, 2)},
		{"late-on-retry", []string{first + "Send Queue Lookup " + claimPattern + " " + activePattern,
			first + "Send Queue Lookup " + createPattern + " Expire " + activePattern}},
		{"retry-after-drop", lost(createPattern+" "+activePattern, 1, 2)},
		// Another tool's cluster under the ID is refused by the first read,
		// before any create.
		{"foreign", []string{hardStop, first}},
		{"identity-unconfirmed", []string{hardStop + createPattern + " active ObserveReady OtherReadback RejectReadback"}},
		{"claim-after-rejection", []string{hardStop + createPattern + " active ObserveReady OtherReadback RejectReadback " +
			"ReapplyRejectedReadback " + first + confirmPattern}},
		{"refused-readback", []string{
			hardStop + createPattern + " active ObserveReady GoneReadback RejectReadback",
			hardStop + createPattern + " active ObserveReady ForbiddenReadback RejectReadback",
		}},
		{"tokenless-replacement", []string{
			first + createPattern + " active ObserveReady OtherReadback RejectReadback DestroyTainted " + first + createPattern + " " + activePattern,
			first + createPattern + " active ObserveReady OtherReadback RejectReadback ReuseTaintedID DestroyTainted LookupFirst",
		}},
	}
}

func boundaryFamilies() []family {
	return []family{
		{"provisional-failure", []string{first + createPattern + " " + heldStop + " provisional " + activePattern}},
		{"persistent-failure", []string{first + createPattern + " " + heldStop + " failed RecordFailure " + replaces + " failed RecordFailure"}},
		{"transport-outage", []string{hardStop + dropPattern + " " + dropPattern}},
	}
}

// selectTrace walks the graph along a pattern of distinct steps, choosing at
// random among the successors that can still complete it.
func selectTrace(m machine, pattern string, rng *rand.Rand, remote string) ([]map[string]any, error) {
	search := traceSearch{m: m, words: strings.Fields(pattern), memo: map[string][]step{}}
	var pending []string
	for _, node := range m.initial {
		if text(m.states[node], "remote", "state") == remote && len(search.successors(node, 0)) > 0 {
			pending = append(pending, node)
		}
	}
	if len(pending) == 0 {
		return nil, fmt.Errorf("TLC graph has no complete trace for %s: %s", remote, pattern)
	}
	node := pick(rng, pending)
	trace := []map[string]any{point("Init", m.states[node])}
	for index := range search.words {
		next := pick(rng, search.successors(node, index))
		node = next.node
		trace = append(trace, point(next.action, m.states[node]))
	}
	return trace, nil
}

// traceSearch finds the successors that can still complete a pattern.
type traceSearch struct {
	m     machine
	words []string
	memo  map[string][]step
}

func (s traceSearch) successors(node string, index int) []step {
	key := node + "/" + strconv.Itoa(index)
	if got, ok := s.memo[key]; ok {
		return got
	}
	var out []step
	if index == len(s.words) {
		current := s.m.states[node]
		// These phases end an apply, and only the next one goes on from there.
		phase := text(current, "phase")
		if len(s.m.edges[node]) == 0 || phase == "identity-unconfirmed" ||
			phase == "takeover-stopped" && number(current, "outstanding") == 0 {
			out = []step{{"", node}}
		}
	}
	for _, next := range s.m.edges[node] {
		if index < len(s.words) && s.words[index] == distinctStep(next.action, s.m.states[node], s.m.states[next.node]) &&
			len(s.successors(next.node, index+1)) > 0 {
			out = append(out, next)
		}
	}
	s.memo[key] = out
	return out
}

// createCases draws one trace per pattern and rounds-1 more from patterns
// picked at random in each family, then rounds mixed retry cases.
func createCases(baseline, boundaries machine, seed uint64, rounds int) ([]map[string]any, error) {
	rng := rand.New(rand.NewPCG(seed, seed))
	var cases []map[string]any
	for _, set := range []struct {
		m        machine
		families []family
	}{{baseline, coreFamilies()}, {boundaries, boundaryFamilies()}} {
		for _, f := range set.families {
			remote := "absent"
			if f.name == "foreign" {
				remote = "active"
			}
			variants := slices.Clone(f.variants)
			for range rounds - 1 {
				variants = append(variants, pick(rng, f.variants))
			}
			for index, variant := range variants {
				trace, err := selectTrace(set.m, variant, rng, remote)
				if err != nil {
					return nil, err
				}
				cases = append(cases, map[string]any{"name": fmt.Sprintf("%s-%d", f.name, index+1), "family": f.name, "trace": trace})
			}
		}
	}
	for index := range rounds {
		mixed, err := mixedRetries(baseline, rng, index+1)
		if err != nil {
			return nil, err
		}
		cases = append(cases, mixed)
	}
	rng.Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
	if err := coversEveryAction(cases, baseline, boundaries); err != nil {
		return nil, err
	}
	return cases, nil
}

// mixedRetries samples the loss budgets of both applies separately, then
// whether the outstanding original POST expires or lands during recovery.
func mixedRetries(m machine, rng *rand.Rand, index int) (map[string]any, error) {
	original := first + strings.Repeat(dropPattern+" ", rng.IntN(createSends))
	recovery := strings.Repeat(dropPattern+" ", rng.IntN(createSends))
	pattern := original + "Send " + hardStop + recovery + claimPattern + " " + activePattern
	if rng.IntN(2) == 1 {
		pattern = original + "Send KillRunner Expire Reapply " + first + recovery + createPattern + " " + activePattern
	}
	trace, err := selectTrace(m, pattern, rng, "absent")
	return map[string]any{"name": fmt.Sprintf("mixed-retries-%d", index), "family": "mixed-retries", "trace": trace}, err
}

func coversEveryAction(cases []map[string]any, machines ...machine) error {
	covered := map[string]bool{}
	for _, c := range cases {
		trace, ok := c["trace"].([]map[string]any)
		if !ok {
			return errors.New("a case without a trace")
		}
		for _, p := range trace {
			covered[text(p, "action")] = true
		}
	}
	if missing := unvisited(covered, machines); len(missing) > 0 {
		return fmt.Errorf("no executable scenario visits: %s", strings.Join(missing, ", "))
	}
	return nil
}

func unvisited(covered map[string]bool, machines []machine) []string {
	missing := map[string]bool{}
	for _, m := range machines {
		for _, links := range m.edges {
			for _, l := range links {
				if !covered[l.action] {
					missing[l.action] = true
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(missing))
}

var platformActions = map[string]bool{"DeliverLate": true, "FinishPriorOperation": true, "FinishTeardown": true,
	"FailTeardown": true, "ForeignCreate": true, "FinishOperation": true, "FinishDelete": true}

// routes is a breadth-first search that keeps the order it found each node
// in, choosing among equally short paths at random.
type routes struct {
	order []string
	path  map[string][]step
}

func shortest(m machine, start string, rng *rand.Rand, allowed func(string) bool) routes {
	r := routes{order: []string{start}, path: map[string][]step{start: {{"Init", start}}}}
	for i := 0; i < len(r.order); i++ {
		node := r.order[i]
		next := slices.Clone(m.edges[node])
		rng.Shuffle(len(next), func(a, b int) { next[a], next[b] = next[b], next[a] })
		for _, s := range next {
			if _, seen := r.path[s.node]; !seen && allowed(s.action) {
				r.path[s.node] = append(slices.Clone(r.path[node]), s)
				r.order = append(r.order, s.node)
			}
		}
	}
	return r
}

func terminal(s state) bool {
	phase := text(s, "phase")
	late := field(s, "late")
	return (phase == "done" || phase == "refused") && (late == false || late == "none")
}

func lateNone(s state) bool {
	late := field(s, "late")
	return late == false || late == "none"
}

func finish(m machine, start string, rng *rand.Rand) ([]step, error) {
	r := shortest(m, start, rng, func(string) bool { return true })
	for _, end := range r.order {
		if terminal(m.states[end]) && field(m.states[end], "recovery") == true {
			return r.path[end][1:], nil
		}
	}
	return nil, fmt.Errorf("interruption has no recovery in the baseline graph from %s", start)
}

func reapplyFrom(m machine, start string) (step, []step, bool) {
	for _, s := range m.edges[start] {
		if s.action != "Reapply" {
			continue
		}
		var client []step
		for _, next := range m.edges[s.node] {
			if !platformActions[next.action] && next.action != "Interrupt" && next.action != "Reapply" {
				client = append(client, next)
			}
		}
		return s, client, len(client) > 0
	}
	return step{}, nil, false
}

// readingFirst recovers with the next apply's first step before any platform
// step, so the next apply reads a teardown or operation still running.
func readingFirst(m machine, start string, rng *rand.Rand) ([]step, error) {
	reapply, client, ok := reapplyFrom(m, start)
	if !ok {
		return nil, nil
	}
	first := pick(rng, client)
	rest, err := finish(m, first.node, rng)
	return append([]step{reapply, first}, rest...), err
}

// readThenLate has the next apply read, then the write left on the wire land
// and the platform settle it before the apply's own next step.
func readThenLate(m machine, start string, rng *rand.Rand) []step {
	if lateNone(m.states[start]) {
		return nil
	}
	reapply, client, ok := reapplyFrom(m, start)
	if !ok {
		return nil
	}
	read := client[0]
	for _, s := range m.edges[read.node] {
		if s.action == "DeliverLate" && number(m.states[s.node], "remote", "admissions") > number(m.states[read.node], "remote", "admissions") {
			if rest := walk(m, s.node, rng, nil, true); rest != nil {
				return append([]step{reapply, read, s}, rest[1:]...)
			}
			return nil
		}
	}
	return nil
}

// walk is one run without interruption that takes the provider's step
// whenever it has one, or the platform's when platformFirst is set. prefer,
// when given, picks among those steps first.
func walk(m machine, start string, rng *rand.Rand, prefer func(state, step) bool, platformFirst bool) []step {
	node, path := start, []step{{"Init", start}}
	for range 80 {
		if terminal(m.states[node]) {
			return path
		}
		steps := walkSteps(m, node, prefer, platformFirst)
		if len(steps) == 0 {
			return nil
		}
		next := pick(rng, steps)
		node = next.node
		path = append(path, next)
	}
	return nil
}

func walkSteps(m machine, node string, prefer func(state, step) bool, platformFirst bool) []step {
	var options, mine []step
	for _, s := range m.edges[node] {
		if s.action == "Interrupt" || s.node == node {
			continue
		}
		options = append(options, s)
		if platformActions[s.action] == platformFirst {
			mine = append(mine, s)
		}
	}
	steps := orElse(mine, options)
	if prefer == nil {
		return steps
	}
	return orElse(slices.DeleteFunc(slices.Clone(steps), func(s step) bool { return !prefer(m.states[node], s) }), steps)
}

func orElse(first, rest []step) []step {
	if len(first) > 0 {
		return first
	}
	return rest
}

type variant struct {
	name string
	path []step
}

func actionsOf(path []step) string {
	names := make([]string, len(path))
	for i, s := range path {
		names[i] = s.action
	}
	return strings.Join(names, " ")
}

// clientFirst gives runs that read before the platform settles, and one that
// loses every answer it can, which spends a retry budget.
func clientFirst(m machine, start string, baseline []step, rng *rand.Rand) []variant {
	seen := map[string]bool{actionsOf(baseline): true}
	loses := func(s state, next step) bool {
		return strings.HasPrefix(next.action, "Lose") && number(m.states[next.node], "remote", "admissions") == number(s, "remote", "admissions")
	}
	var found []variant
	for i := range 7 {
		name, prefer := fmt.Sprintf("client-first-%d", i), func(state, step) bool { return true }
		if i == 6 {
			name, prefer = "lose-first", loses
		}
		if path := walk(m, start, rng, prefer, false); path != nil && !seen[actionsOf(path)] {
			seen[actionsOf(path)] = true
			found = append(found, variant{name, path})
		}
	}
	return found
}

func cutLabel(model string, s state) string {
	if model == "destroy" {
		return text(s, "phase") + "-" + text(s, "remote", "state")
	}
	return text(s, "phase") + "-" + text(s, "intent") + "-" + text(s, "remote", "state")
}

func interrupted(model string, m machine, before routes, rng *rand.Rand) ([]variant, error) {
	cuts := map[string][][]step{}
	for _, node := range before.order {
		for _, s := range m.edges[node] {
			if s.action == "Interrupt" {
				label := cutLabel(model, m.states[node])
				cuts[label] = append(cuts[label], append(slices.Clone(before.path[node]), s))
			}
		}
	}
	var out []variant
	for _, label := range slices.Sorted(maps.Keys(cuts)) {
		found, err := cutVariants(m, "interrupt-"+label, pick(rng, cuts[label]), rng)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

func cutVariants(m machine, name string, prefix []step, rng *rand.Rand) ([]variant, error) {
	stopped := prefix[len(prefix)-1].node
	short, err := finish(m, stopped, rng)
	if err != nil {
		return nil, err
	}
	out := []variant{{name, append(slices.Clone(prefix), short...)}}
	reading, err := readingFirst(m, stopped, rng)
	if err != nil {
		return nil, err
	}
	if reading != nil && actionsOf(reading) != actionsOf(short) {
		out = append(out, variant{name + "-read-first", append(slices.Clone(prefix), reading...)})
	}
	if settling := readThenLate(m, stopped, rng); settling != nil {
		out = append(out, variant{name + "-read-then-late", append(slices.Clone(prefix), settling...)})
	}
	return lateAdmitted(m, name, prefix, out, rng)
}

func lateAdmitted(m machine, name string, prefix []step, out []variant, rng *rand.Rand) ([]variant, error) {
	stopped := prefix[len(prefix)-1].node
	if lateNone(m.states[stopped]) {
		return out, nil
	}
	var admitted []step
	for _, s := range m.edges[stopped] {
		if s.action == "DeliverLate" && number(m.states[stopped], "remote", "admissions") < number(m.states[s.node], "remote", "admissions") {
			admitted = append(admitted, s)
		}
	}
	if len(admitted) == 0 {
		return out, nil
	}
	late := pick(rng, admitted)
	rest, err := finish(m, late.node, rng)
	return append(out, variant{name + "-late-admitted", append(append(slices.Clone(prefix), late), rest...)}), err
}

func familyOf(model string, s state) string {
	if model == "destroy" {
		if number(s, "remote", "uid") == 2 {
			return "foreign-" + text(s, "policy")
		}
		return text(s, "remote", "state") + "-" + text(s, "policy")
	}
	sc, ok := field(s, "scenario").(map[string]any)
	if !ok {
		return "unknown"
	}
	switch {
	case text(sc, "kind") == "cluster" && number(sc, "wantGPU") == 0:
		return "cluster-to-zero"
	case text(sc, "kind") == "cluster":
		return "cluster-mixed-grow"
	case field(sc, "exists") == false:
		return "group-missing-pool"
	case number(sc, "wantGPU") < 0:
		return "group-drop-and-grow"
	case number(sc, "gpu") == 0:
		return "group-from-zero-refused"
	case number(sc, "wantGPU") == 0 && field(sc, "managed") == true:
		return "group-mixed-replacement"
	case number(sc, "wantGPU") == 0:
		return "group-add-replacement"
	}
	return "group-add-and-grow"
}

func modelCases(model string, m machine, rng *rand.Rand, project func([]step) ([]step, error)) ([]map[string]any, error) {
	var out []map[string]any
	for _, start := range m.initial {
		fam := familyOf(model, m.states[start])
		before := shortest(m, start, rng, func(action string) bool { return action != "Interrupt" })
		var baseline []step
		for _, end := range before.order {
			if terminal(m.states[end]) {
				baseline = before.path[end]
				break
			}
		}
		cuts, err := interrupted(model, m, before, rng)
		if err != nil {
			return nil, err
		}
		variants := append(append([]variant{{"baseline", baseline}}, cuts...), clientFirst(m, start, baseline, rng)...)
		for _, v := range variants {
			if project != nil {
				v.path, err = project(v.path)
				if err != nil {
					return nil, fmt.Errorf("%s-%s: %w", fam, v.name, err)
				}
			}
			trace := make([]map[string]any, len(v.path))
			for i, s := range v.path {
				trace[i] = point(s.action, m.states[s.node])
			}
			out = append(out, map[string]any{"model": model, "family": fam, "name": fam + "-" + v.name, "trace": trace})
		}
	}
	return out, nil
}

// The protocol replay has one Plan step through admission. Fold only the
// immediate Preflight edge into it. TLC still explores interruption between
// the two. The replay has no input for live count omission.
// Keep the extra TLC cases out of the seeded draw. The import & carried
// resize fixtures have their own provider tests, and so do refused growth
// resends, because the replay can't refuse a resend.
func projectScaleReplay(m *machine) error {
	m.initial = slices.DeleteFunc(m.initial, func(id string) bool {
		return field(m.states[id], "scenario", "confirmed") != nil ||
			field(m.states[id], "scenario", "catalogPath") != nil
	})
	for _, links := range m.edges {
		for i, link := range links {
			if link.action != "Plan" {
				continue
			}
			if text(m.states[link.node], "phase") == "preflight" {
				next := m.edges[link.node]
				j := slices.IndexFunc(next, func(s step) bool { return s.action == "Preflight" })
				if j < 0 {
					return fmt.Errorf("missing Preflight after Plan at %s", link.node)
				}
				links[i].node = next[j].node
			}
		}
	}
	return nil
}

func lifecycleCases(destroy, scale machine, seed uint64) ([]map[string]any, error) {
	rng := rand.New(rand.NewPCG(seed, seed))
	destroyCases, err := modelCases("destroy", destroy, rng, nil)
	if err != nil {
		return nil, err
	}
	if err = projectScaleReplay(&scale); err != nil {
		return nil, err
	}
	orderScaleReplay(scale)
	// Preserve the random draws for lost answers and crashes. The live replay
	// cancels the provider after a verified 201, so take the graceful edge
	// for those cuts using the full TLC graph.
	draw := scale
	draw.edges = make(map[string][]step, len(scale.edges))
	for node, edges := range scale.edges {
		draw.edges[node] = slices.DeleteFunc(slices.Clone(edges), func(s step) bool {
			return s.action == "KeepInterruptedReplacement"
		})
	}
	scaleCases, err := modelCases("scale", draw, rng, scale.gracefulReplacement)
	if err != nil {
		return nil, err
	}
	pinned, err := pinnedFaults(draw)
	return append(append(destroyCases, scaleCases...), pinned...), err
}

// gracefulReplacement follows the same platform and client schedule over the
// kept-UID branch. Every projected step must exist in the TLC graph.
func (m machine) gracefulReplacement(path []step) ([]step, error) {
	for i := 1; i < len(path); i++ {
		node := path[i-1].node
		before := m.states[node]
		if path[i].action != "Interrupt" || text(before, "intent") != "create" ||
			number(before, "remote", "uid") != 2 || field(before, "lostOwnership") != false {
			continue
		}
		path = slices.Clone(path)
		for j := i; j < len(path); j++ {
			action := path[j].action
			if j == i {
				action = "KeepInterruptedReplacement"
			}
			want := maps.Clone(m.states[path[j].node])
			want["lostOwnership"] = false
			edges := m.edges[node]
			k := slices.IndexFunc(edges, func(s step) bool {
				return s.action == action && reflect.DeepEqual(m.states[s.node], want)
			})
			if k < 0 {
				return nil, fmt.Errorf("kept replacement has no TLC edge for %s from %s", action, node)
			}
			path[j], node = edges[k], edges[k].node
		}
		break
	}
	return path, nil
}

const (
	providerTests = "./internal/provider"
	createTest    = "TestClusterCreateModelReplay"
)

var (
	lifecycleTests = []string{"TestClusterDestroyModelReplay", "TestGroupScaleModelReplay",
		"TestDestroySendsNothingToAnotherClusterUnderTheID", "TestClusterTagLoss", "TestAStoppedClusterTakeoverIsFinishedByTheNextApply"}
	identityTests = []string{"TestAnInstanceGroupCreateKeepsTheUIDItWasAnswered",
		"TestAnInstanceGroupDestroyLeavesAGroupMadeSinceThePlan", "TestADestroyLeavesAnObjectMadeSinceThePlan",
		"TestInstanceGroupReplacementTimingReplay"}
)

// TestTheReplayedTestsExist detects renamed or deleted tests referenced by the
// model run. Without this check, go test would exit 0 even if -run matched no
// tests.
func TestTheReplayedTestsExist(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", providerTests, "*_test.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no provider tests found: %v", err)
	}
	var source strings.Builder
	for _, file := range files {
		content, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		source.Write(content)
	}
	for _, name := range slices.Concat([]string{createTest}, lifecycleTests, identityTests) {
		if !strings.Contains(source.String(), "\nfunc "+name+"(") {
			t.Errorf("the model run names %s, and no provider test has that name", name)
		}
	}
}

// replay runs the provider's replay tests on the generated traces, and the
// identity checks of an instance group against another tool's group, keeping
// each run's output in out. A test or case that fails on an open finding is
// named in known-failures.txt: it runs on its own and must still fail, so the
// list drops it once its fix lands.
func replay(t *testing.T, out string, seed uint64) {
	t.Helper()
	known, says := knownFailures(t, "known-failures.txt", seed)
	scripts := "FORMAL_REPLAY_JSON=" + filepath.Join(out, "scripts.json")
	lifecycle := "FORMAL_LIFECYCLE_JSON=" + filepath.Join(out, "lifecycle.json")
	identity := "FORMAL_REPLACEMENT_REPLAY=1"
	t.Run("create", func(t *testing.T) {
		goTest(t, out, "create", providerTests, []string{scripts}, true, passing(createTest, known)...)
	})
	t.Run("lifecycle", func(t *testing.T) {
		for _, test := range lifecycleTests {
			if args := passing(test, known); len(args) > 0 {
				goTest(t, out, "lifecycle-"+test, providerTests, []string{lifecycle}, true, args...)
			}
		}
	})
	t.Run("identity", func(t *testing.T) {
		for _, test := range identityTests {
			if args := passing(test, known); len(args) > 0 {
				goTest(t, out, "identity-"+test, providerTests, []string{identity}, true, args...)
			}
		}
	})
	t.Run("known failures", func(t *testing.T) {
		stillFailing(t, out, providerTests, []string{scripts, lifecycle, identity}, known, says)
	})
}

// passing gives the go test flags for one top-level replay without its known
// failures. A whole test listed is left out, and only its own cases are skipped.
func passing(test string, known []string) []string {
	if slices.Contains(known, test) {
		return nil
	}
	var skip []string
	for _, name := range known {
		if sub, ok := strings.CutPrefix(name, test+"/"); ok {
			skip = append(skip, sub)
		}
	}
	args := []string{"-run", replaySelector(test, nil)}
	if len(skip) > 0 {
		args = append(args, "-skip", replaySelector(test, skip))
	}
	return args
}

func replaySelector(test string, subs []string) string {
	root := "^" + regexp.QuoteMeta(test) + "$"
	if len(subs) == 0 {
		return root
	}
	var paths []string
	// Go uses the first matching alternative, even for a partial match.
	// Sorting puts a listed parent before any listed descendants.
	for _, sub := range slices.Sorted(slices.Values(subs)) {
		parts := strings.Split(sub, "/")
		for i, part := range parts {
			parts[i] = "^" + regexp.QuoteMeta(part) + "$"
		}
		paths = append(paths, root+"/"+strings.Join(parts, "/"))
	}
	return strings.Join(paths, "|")
}

func TestKnownFailureSkipIsScopedToItsTopLevelTest(t *testing.T) {
	out := t.TempDir()
	var output strings.Builder
	for _, test := range []string{"TestKnownFailureCollisionListed", "TestKnownFailureCollisionUnlisted"} {
		output.WriteString(goTest(t, out, "known-failure-collision-"+test, "./formal",
			[]string{"FORMAL_KNOWN_COLLISION=1"}, test == "TestKnownFailureCollisionListed",
			passing(test, []string{"TestKnownFailureCollisionListed/late"})...))
	}
	if !strings.Contains(output.String(), "--- FAIL: TestKnownFailureCollisionUnlisted/late ") {
		t.Errorf("the passing replay hid TestKnownFailureCollisionUnlisted/late:\n%s", output.String())
	}
}

func TestKnownFailureCollisionListed(t *testing.T)   { knownFailureCollision(t) }
func TestKnownFailureCollisionUnlisted(t *testing.T) { knownFailureCollision(t) }
func knownFailureCollision(t *testing.T) {
	t.Helper()
	if os.Getenv("FORMAL_KNOWN_COLLISION") == "" {
		t.Skip("run by TestKnownFailureSkipIsScopedToItsTopLevelTest")
	}
	t.Run("late", func(t *testing.T) { t.Error("regression in " + t.Name()) })
}

func TestKnownFailureSelectorsKeepNestedPaths(t *testing.T) {
	const test = "TestKnownFailureFixtureWithNestedCases"
	const finding = "a nested open finding"
	known := []string{test + "/pool.v1/late", test + "/parent/child", test + "/flat", test + "/parent"}
	env := []string{"FORMAL_KNOWN_NESTED=1"}
	controls := []string{test + "/pool.v1/early", test + "/poolXv1/late"}
	t.Run("passing replays", func(t *testing.T) {
		out := goTest(t, t.TempDir(), "nested-passing", "./formal", env, true, passing(test, known)...)
		for _, control := range controls {
			if !strings.Contains(out, "=== RUN   "+control+"\n") {
				t.Errorf("passing replays omitted %s", control)
			}
		}
		for _, name := range known {
			if strings.Contains(out, "=== RUN   "+name+"\n") {
				t.Errorf("listed case %s ran in passing replays", name)
			}
		}
	})
	t.Run("expected failures", func(t *testing.T) {
		dir := t.TempDir()
		says := make(map[string]string, len(known))
		for _, name := range known {
			says[name] = finding
		}
		stillFailing(t, dir, "./formal", env, known, says)
		out, err := os.ReadFile(filepath.Join(dir, "known-failures-"+test+".log"))
		if err != nil {
			t.Fatal(err)
		}
		for _, control := range controls {
			if strings.Contains(string(out), "=== RUN   "+control+"\n") {
				t.Errorf("expected failures ran unlisted case %s", control)
			}
		}
	})
}

func TestKnownFailureFixtureWithNestedCases(t *testing.T) {
	if os.Getenv("FORMAL_KNOWN_NESTED") == "" {
		t.Skip("run by TestKnownFailureSelectorsKeepNestedPaths")
	}
	fails := func(t *testing.T) { t.Error("a nested open finding") }
	t.Run("pool.v1", func(t *testing.T) {
		t.Run("late", fails)
		t.Run("early", func(*testing.T) {})
	})
	t.Run("poolXv1", func(t *testing.T) { t.Run("late", func(*testing.T) {}) })
	t.Run("parent", func(t *testing.T) { t.Run("child", fails) })
	t.Run("flat", fails)
}

// stillFailing runs each test with known failures on its own, all of it when
// the list names it whole and only its listed cases otherwise, and fails the
// test for each listed name that passes. An empty list has nothing to run.
func stillFailing(t *testing.T, out, pkg string, env, known []string, says map[string]string) {
	t.Helper()
	if len(known) == 0 {
		t.Skip("known-failures.txt lists no case")
	}
	cases := knownCases(known)
	var output strings.Builder
	for _, test := range slices.Sorted(maps.Keys(cases)) {
		output.WriteString(goTest(t, out, "known-failures-"+test, pkg, env, false, "-run", replaySelector(test, cases[test])))
	}
	for _, e := range stillFailingErrors(output.String(), known, says) {
		t.Error(e)
	}
}

// stillFailingErrors is what the known failures step reports for go test -v
// output: each listed case that no longer fails, or fails without its text.
func stillFailingErrors(output string, known []string, says map[string]string) []string {
	logged, _ := logLines(output)
	var errs []string
	for _, name := range known {
		switch text := loggedUnder(logged, name); {
		case !strings.Contains(output, "--- FAIL: "+name+" "):
			errs = append(errs, name+" in known-failures.txt doesn't fail any more. Drop it from the list.")
		case !strings.Contains(text, says[name]):
			errs = append(errs, fmt.Sprintf("%s fails, but not with %q as known-failures.txt says. It logged:\n%s", name, says[name], text))
		}
	}
	return errs
}

// loggedUnder is everything a test and its subtests logged.
func loggedUnder(logged map[string][]string, name string) string {
	var lines []string
	for _, test := range slices.Sorted(maps.Keys(logged)) {
		if test == name || strings.HasPrefix(test, name+"/") {
			lines = append(lines, logged[test]...)
		}
	}
	return strings.Join(lines, "\n")
}

// knownCases groups the known failures by test, with no cases for a test the
// list names whole.
func knownCases(known []string) map[string][]string {
	cases := map[string][]string{}
	for _, name := range known {
		test, sub, ok := strings.Cut(name, "/")
		if !ok || slices.Contains(known, test) {
			cases[test] = nil
			continue
		}
		cases[test] = append(cases[test], sub)
	}
	return cases
}

// formalSeeds are the seeds CI replays. known-failures.txt has a section for
// each, and FORMAL_SEED takes no other.
var formalSeeds = []uint64{55, 7, 13}

var knownName = regexp.MustCompile(`^Test[A-Za-z0-9_]+(/[A-Za-z0-9._-]+)*$`)

// emptyKnownFailures is a list with every section and no name.
const emptyKnownFailures = "# Replay cases that fail on an open finding.\n[every seed]\n[seed 55]\n[seed 7]\n[seed 13]\n"

// formalSeed is FORMAL_SEED, one of formalSeeds. Unset, it's 55, except under
// CI, which GitHub Actions sets, where a job that lost its seed would replay
// 55 again unnoticed.
func formalSeed() (uint64, error) {
	s := os.Getenv("FORMAL_SEED")
	if s == "" {
		if os.Getenv("CI") != "" {
			return 0, errors.New("FORMAL_SEED must be set under CI")
		}
		return 55, nil
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || !slices.Contains(formalSeeds, n) {
		return 0, fmt.Errorf("FORMAL_SEED is %q, want one of %v", s, formalSeeds)
	}
	return n, nil
}

// knownFailures reads the names known-failures.txt lists for seed, and the
// text each one's failure must log.
func knownFailures(t *testing.T, path string, seed uint64) ([]string, map[string]string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	names, says, err := parseKnownFailures(string(body), seed)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return names, says
}

// parseKnownFailures returns the names under seed's "[seed N]" header and
// under "[every seed]". A replay case's name depends on the seed's draw, and
// an identity test's doesn't. Those headers, one per seed in formalSeeds,
// each appear exactly once, and every other line is blank, a "#" comment or
// an entry under a header: a test name, ": ", and the text its failure logs.
func parseKnownFailures(body string, seed uint64) ([]string, map[string]string, error) {
	if !slices.Contains(formalSeeds, seed) {
		return nil, nil, fmt.Errorf("seed %d isn't one of %v", seed, formalSeeds)
	}
	seen := map[string]bool{"[every seed]": false}
	for _, s := range formalSeeds {
		seen[fmt.Sprintf("[seed %d]", s)] = false
	}
	mine := map[string]bool{"[every seed]": true, fmt.Sprintf("[seed %d]", seed): true}
	section := ""
	var names []string
	says := map[string]string{}
	for i, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		done, header := seen[line]
		name, text, _ := strings.Cut(line, ": ")
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case header && done:
			return nil, nil, fmt.Errorf("line %d: %s appears twice", i+1, line)
		case header:
			seen[line], section = true, line
		case !knownName.MatchString(name):
			return nil, nil, fmt.Errorf("line %d: %q is no header, comment or test name", i+1, line)
		case strings.TrimSpace(text) == "":
			return nil, nil, fmt.Errorf("line %d: %s gives no text its failure logs", i+1, name)
		case section == "":
			return nil, nil, fmt.Errorf("line %d: %s comes before any header", i+1, name)
		case mine[section]:
			names = append(names, name)
			says[name] = strings.TrimSpace(text)
		}
	}
	for _, h := range slices.Sorted(maps.Keys(seen)) {
		if !seen[h] {
			return nil, nil, fmt.Errorf("no %s section", h)
		}
	}
	return names, says, nil
}

// TestAnEmptyKnownFailuresListPasses checks the gate once every finding is
// fixed: with only comments in the list, the known failures step has nothing
// to run and passes, and the replay steps skip nothing.
func TestAnEmptyKnownFailuresListPasses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known-failures.txt")
	if err := os.WriteFile(path, []byte(emptyKnownFailures), 0o600); err != nil {
		t.Fatal(err)
	}
	known, _ := knownFailures(t, path, 55)
	if len(known) != 0 {
		t.Fatalf("a list with every section empty names %q", known)
	}
	for _, test := range slices.Concat(lifecycleTests, identityTests) {
		if args := passing(test, known); slices.Contains(args, "-skip") {
			t.Errorf("the replay steps skip cases from an empty list: %q", args)
		}
	}
	// With no traces the replays skip and go test passes, which a step that
	// still ran would take as a known failure that no longer fails.
	if !t.Run("known failures", func(t *testing.T) {
		stillFailing(t, t.TempDir(), providerTests, []string{"FORMAL_LIFECYCLE_JSON=", "FORMAL_REPLACEMENT_REPLAY="}, known, nil)
	}) {
		t.Error("the known failures step fails on an empty list")
	}
}

// goTest runs a package's tests with the environment settings given, keeps
// the output in out/step.log, and fails the test, naming every failing case,
// when the outcome isn't the one wanted.
func goTest(t *testing.T, out, step, pkg string, env []string, pass bool, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"test", pkg, "-count=1", "-v"}, args...)...)
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	log := filepath.Join(out, step+".log")
	if writeErr := os.WriteFile(log, output, 0o600); writeErr != nil {
		t.Error(writeErr)
	}
	if (err == nil) != pass {
		t.Errorf("go test %s: passed %v, want %v. Full output in %s\n%s",
			strings.Join(args, " "), err == nil, pass, log, failures(string(output)))
	}
	return string(output)
}

// failures names every failing case in go test -v output, each with the last
// lines it logged. Output with no failing case, such as a build error or a
// panic, comes back as its last 40 lines.
func failures(output string) string {
	lines := strings.Split(output, "\n")
	logged, failed := logLines(output)
	if len(failed) == 0 {
		return strings.Join(lines[max(0, len(lines)-40):], "\n")
	}
	var report []string
	for _, name := range failed {
		if !slices.ContainsFunc(failed, func(other string) bool { return strings.HasPrefix(other, name+"/") }) {
			lines := logged[name]
			report = append(report, "--- FAIL: "+name)
			report = append(report, lines[max(0, len(lines)-15):]...)
		}
	}
	return strings.Join(report, "\n")
}

// TestKnownFailureWhole and TestKnownFailureCases stand in for provider
// tests on the known failures list. They run only when
// TestAWholeKnownFailureIsRunWhole sets FORMAL_KNOWN_FIXTURE.
func TestKnownFailureWhole(t *testing.T) {
	knownFailureFixture(t, "breaks")
}

func TestKnownFailureCases(t *testing.T) {
	knownFailureFixture(t, "fails")
}

func knownFailureFixture(t *testing.T, failing string) {
	t.Helper()
	if os.Getenv("FORMAL_KNOWN_FIXTURE") == "" {
		t.Skip("run by TestAWholeKnownFailureIsRunWhole")
	}
	t.Run("holds", func(*testing.T) {})
	t.Run(failing, func(t *testing.T) { t.Error("an open finding") })
}

// TestAWholeKnownFailureIsRunWhole checks a list that names a whole test
// beside one case of another: the whole test runs every case, the one that
// fails included, so it still counts as failing.
func TestAWholeKnownFailureIsRunWhole(t *testing.T) {
	known := []string{"TestKnownFailureWhole", "TestKnownFailureCases/fails"}
	if !t.Run("known failures", func(t *testing.T) {
		says := map[string]string{"TestKnownFailureWhole": "an open finding", "TestKnownFailureCases/fails": "an open finding"}
		stillFailing(t, t.TempDir(), "./formal", []string{"FORMAL_KNOWN_FIXTURE=1"}, known, says)
	}) {
		t.Error("a whole test on the list is reported as passing")
	}
}

// pinnedFaults are three traces with a fault at a resend: an instance group
// scale refused 409 busy while a late one runs, folded into the step before,
// an instance group DELETE whose admitted answer is lost, confirmed by a read
// before any resend, and a cluster scale refused 409 busy while a late one
// runs, which waits it out. Every seed replays them, found by a fixed draw.
func pinnedFaults(scale machine) ([]map[string]any, error) {
	rng := rand.New(rand.NewPCG(1, 1))
	faults := []struct {
		name, family string
		at           func(before, after state, s step) bool
	}{
		{"busy-scale", "group-", func(before, _ state, s step) bool {
			return s.action == "Dispatch" && text(before, "intent") == "scale" && text(before, "remote", "state") == "scaling"
		}},
		{"lost-delete", "group-", func(before, after state, s step) bool {
			return s.action == "LoseAnswer" && text(before, "intent") == "delete" &&
				number(after, "remote", "admissions") > number(before, "remote", "admissions")
		}},
		{"busy-scale-on-the-wire", "cluster-to-zero", func(before, _ state, s step) bool {
			return s.action == "Answer" && text(before, "intent") == "scale" && text(before, "remote", "state") == "scaling"
		}},
	}
	out := make([]map[string]any, 0, len(faults))
	for _, f := range faults {
		path, err := pinnedPath(scale, rng, f.family, f.at)
		if err != nil {
			return nil, fmt.Errorf("pinned %s: %w", f.name, err)
		}
		trace := make([]map[string]any, len(path))
		for i, s := range path {
			trace[i] = point(s.action, scale.states[s.node])
		}
		fam := familyOf("scale", scale.states[path[0].node])
		out = append(out, map[string]any{"model": "scale", "family": fam, "name": fam + "-pinned-" + f.name, "trace": trace})
	}
	return out, nil
}

// pinnedPath is the shortest run in a family to a step at matches, then on
// to a terminal state.
func pinnedPath(m machine, rng *rand.Rand, family string, at func(before, after state, s step) bool) ([]step, error) {
	for _, start := range m.initial {
		if !strings.HasPrefix(familyOf("scale", m.states[start]), family) {
			continue
		}
		r := shortest(m, start, rng, func(string) bool { return true })
		for _, node := range r.order {
			for _, s := range m.edges[node] {
				if !at(m.states[node], m.states[s.node], s) {
					continue
				}
				if rest := toTerminal(m, s.node, rng); rest != nil {
					return append(append(slices.Clone(r.path[node]), s), rest...), nil
				}
			}
		}
	}
	return nil, errors.New("no run in the family has the fault")
}

// toTerminal finishes the run with no further fault.
func toTerminal(m machine, start string, rng *rand.Rand) []step {
	r := shortest(m, start, rng, func(action string) bool { return action != "LoseAnswer" && action != "Interrupt" })
	for _, end := range r.order {
		if terminal(m.states[end]) {
			return r.path[end][1:]
		}
	}
	return nil
}

// TestKnownFailuresAreReadForTheirSeed checks a seed gets the names under its
// own header and under "[every seed]", and none of another seed's.
func TestKnownFailuresAreReadForTheirSeed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known-failures.txt")
	body := "# A comment.\n[every seed]\nTestIdentity/always: a\n\n[seed 55]\nTestReplay/fifty-five: b\n[seed 7]\n# Another comment.\nTestReplay/seven: c\n[seed 13]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for seed, want := range map[uint64][]string{
		55: {"TestIdentity/always", "TestReplay/fifty-five"},
		7:  {"TestIdentity/always", "TestReplay/seven"},
		13: {"TestIdentity/always"},
	} {
		if got, _ := knownFailures(t, path, seed); !slices.Equal(got, want) {
			t.Errorf("seed %d reads %q, want %q", seed, got, want)
		}
	}
}

// TestMalformedKnownFailuresAreRefused checks every list the parser must
// refuse, each a mistake that would otherwise drop or misplace entries.
func TestMalformedKnownFailuresAreRefused(t *testing.T) {
	const tail = "[seed 7]\n[seed 13]\n"
	for _, tc := range []struct{ name, body, says string }{
		{"a misspelt seed header", "[every seed]\n[seed 55]\n[seed 7x]\nTestA/b: x\n[seed 7]\n[seed 13]\n", "no header"},
		{"a seed CI doesn't replay", "[every seed]\n[seed 55]\n[seed 1]\n" + tail, "no header"},
		{"a header twice", "[every seed]\n[seed 55]\n[seed 7]\nTestA/b: x\n" + tail, "twice"},
		{"a missing seed section", "[every seed]\n[seed 55]\n[seed 7]\n", "no [seed 13] section"},
		{"a missing every seed section", "[seed 55]\n" + tail, "no [every seed] section"},
		{"a name before any header", "TestA/b: x\n[every seed]\n[seed 55]\n" + tail, "before any header"},
		{"a name without the text its failure logs", "[every seed]\nTestA/b\n[seed 55]\n" + tail, "gives no text"},
		{"a line that is no name", "[every seed]\nnot a test\n[seed 55]\n" + tail, "no header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := parseKnownFailures(tc.body, 55)
			if err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("error = %v, want one saying %q", err, tc.says)
			}
		})
	}
	if _, _, err := parseKnownFailures(emptyKnownFailures, 1); err == nil {
		t.Error("a seed CI doesn't replay was read")
	}
}

// TestFormalSeedRule checks FORMAL_SEED is one of formalSeeds, and that CI
// must set it.
func TestFormalSeedRule(t *testing.T) {
	for _, tc := range []struct {
		name, seed, ci string
		want           uint64
		ok             bool
	}{
		{"unset outside CI", "", "", 55, true},
		{"unset under CI", "", "true", 0, false},
		{"seed 7 under CI", "7", "true", 7, true},
		{"seed 13", "13", "", 13, true},
		{"a seed CI doesn't replay", "1", "", 0, false},
		{"not a number", "seven", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FORMAL_SEED", tc.seed)
			t.Setenv("CI", tc.ci)
			got, err := formalSeed()
			if (err == nil) != tc.ok || got != tc.want {
				t.Errorf("seed %d, error %v: want %d, ok %v", got, err, tc.want, tc.ok)
			}
		})
	}
}

// logLines is what each test in go test -v output logged, by test name, and
// the tests that failed, in order.
func logLines(output string) (map[string][]string, []string) {
	logged := map[string][]string{}
	var failed []string
	current := ""
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) > 2 && fields[0] == "---" && fields[1] == "FAIL:":
			failed = append(failed, fields[2])
		case len(fields) > 0 && fields[0] == "---":
		case len(fields) > 2 && fields[0] == "===":
			current = fields[2]
		case strings.HasPrefix(line, "    "):
			logged[current] = append(logged[current], line)
		}
	}
	return logged, failed
}

// TestAKnownFailureMustFailTheSameWay checks the known failures step flags a
// listed case that no longer fails, and one that fails without its text, so a
// new regression inside a known failure doesn't hide behind it.
func TestAKnownFailureMustFailTheSameWay(t *testing.T) {
	failing := "=== RUN   TestX\n=== RUN   TestX/a\n    x_test.go:1: an open finding\n--- FAIL: TestX (0.00s)\n    --- FAIL: TestX/a (0.00s)\n"
	passing := "=== RUN   TestX\n=== RUN   TestX/a\n--- PASS: TestX (0.00s)\n    --- PASS: TestX/a (0.00s)\n"
	for _, tc := range []struct{ name, output, says, want string }{
		{"the same failure", failing, "an open finding", ""},
		{"another failure", failing, "another reason", "fails, but not with"},
		{"no failure", passing, "an open finding", "doesn't fail any more"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := stillFailingErrors(tc.output, []string{"TestX/a"}, map[string]string{"TestX/a": tc.says})
			if got := strings.Join(errs, "\n"); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("errors %q, want one saying %q", got, tc.want)
			}
		})
	}
}

// A failed plan and a failed apply used to share the same recovery message.
// Neither establishes that the platform refused a duplicate create.
func TestReplacementReplayRejectsUnrelatedErrors(t *testing.T) {
	_, reasons := knownFailures(t, "known-failures.txt", 55)
	const parent = "TestInstanceGroupReplacementTimingReplay"
	for _, timing := range []string{"late-admission", "admitted-reply-dropped"} {
		name := parent + "/" + timing
		for _, detail := range []string{"planning failed", "request timed out", "forbidden"} {
			line := "next apply could not recover the replacement UID: " + detail
			log := fmt.Sprintf("=== RUN   %s\n    replay_test.go:1: %s\n--- FAIL: %s (0.00s)\n", name, line, name)
			if errs := stillFailingErrors(log, []string{name}, reasons); len(errs) != 1 || !strings.Contains(errs[0], "fails, but not with") {
				t.Errorf("%s accepted an unrelated error %q, got %v", name, detail, errs)
			}
		}
	}
}
