package realapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"go.yaml.in/yaml/v3"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

const settleVariable = "REAL_API_SETTLE_WAIT"

// verdict classifies a change found during refresh. A late value is right if a
// second read or the requested value confirms it. A pending value may still
// match. Other values are wrong.
type verdict int

const (
	wrong verdict = iota
	pending
	right
)

func worst(verdicts ...verdict) verdict { return slices.Min(append(verdicts, right)) }

// settleTime returns the configured wait for late values or defaults to the
// run's operation limit. Some hosts still weren't ready after two hours.
func settleTime() (time.Duration, error) {
	if os.Getenv(settleVariable) != "" {
		return seconds(settleVariable, 0)
	}
	return time.ParseDuration(operationLimit())
}

type planJudgment struct {
	found             verdict
	why, claim, notes []string
	log               string
}

func (w walkthroughRun) cleanPlan(ctx context.Context, step, dir, file string) error {
	wait, err := settleTime()
	if err != nil {
		return err
	}
	quiet := *w.runner
	quiet.results, quiet.heartbeat = "", 0
	quiet.hardware = false // the loop below repeats, under one deadline
	quiet.dir = filepath.Join(quiet.dir, step+"-plans")
	if err := os.MkdirAll(quiet.dir, 0o700); err != nil {
		return err
	}
	quiet.until = time.Now().Add(wait)
	reads, cancel := context.WithDeadline(ctx, quiet.until)
	defer cancel()
	return w.settlePlans(ctx, reads, &quiet, step, dir, file, wait)
}

func (w walkthroughRun) settlePlans(ctx, reads context.Context, quiet *tfRun, step, dir, file string, wait time.Duration) error {
	taken := 0
	var last []string
	log := filepath.Join(quiet.dir, "plan-1.log")
	for attempt := 1; reads.Err() == nil; attempt++ {
		name := fmt.Sprintf("plan-%d", attempt)
		log = filepath.Join(quiet.dir, name+".log")
		judgment := w.planAttempt(ctx, reads, quiet, name, dir, file)
		if judgment.why == nil && reads.Err() == nil {
			w.tellClaim(step, judgment.claim)
			w.passSettled(step, attempt, taken, judgment.notes)
			return nil
		}
		if judgment.found == right && reads.Err() == nil {
			refreshed, result := w.takeIn(ctx, reads, quiet, dir, fmt.Sprintf("refresh-%d", attempt))
			taken += refreshed
			if result.why != nil {
				judgment.found, judgment.why = result.found, result.why
				log = result.log
			}
		}
		if len(last) == 0 || reads.Err() == nil {
			last = judgment.why
		}
		if judgment.found == wrong && reads.Err() == nil {
			w.tellClaim(step, judgment.claim)
			return w.failSettling(step, log, strings.Join(last, ", "))
		}
		quiet.o.note("%s: %s", step, strings.Join(last, ", "))
		if sleep(reads, min(5*time.Second*time.Duration(attempt), time.Minute)) != nil {
			break
		}
	}
	if ctx.Err() != nil {
		w.runner.result("STOP", filepath.Base(w.runner.dir)+"/"+step, "interrupted")
		return errStopped
	}
	if len(last) == 0 {
		last = []string{"waiting for a complete plan and its second reads"}
	}
	return w.failSettling(step, log, fmt.Sprintf("still not settled after %s: %s", took(wait), strings.Join(last, ", ")))
}

func (w walkthroughRun) failSettling(step, log, why string) error {
	err := fail("%s. Log: %s", why, log)
	w.runner.failStep(step, err)
	return err
}

func (w walkthroughRun) passSettled(step string, attempt, taken int, notes []string) {
	detail := fmt.Sprintf("plan %d is quiet and complete, after %d refreshes of late values", attempt, taken)
	if w.onLandscape() {
		detail += ", and the final state was checked"
	}
	for _, note := range notes {
		w.runner.o.note("%s: %s", step, note)
		detail += ". " + note
	}
	w.runner.passPoolStep(step, detail)
}

func (w walkthroughRun) tellClaim(step string, faults []string) {
	if w.onClaim != nil {
		w.onClaim(step, faults)
	}
}

func (w walkthroughRun) onLandscape() bool {
	return w.mode == hwReal && w.hw != nil && w.hw.land != nil
}

func commandJudgment(err error, log string) planJudgment {
	if reasons := passingErrors(readText(log), false); len(reasons) > 0 {
		return planJudgment{found: pending, why: reasons}
	}
	reasons := firstErrors(log, 3)
	if len(reasons) == 0 {
		reasons = []string{err.Error()}
	}
	return planJudgment{found: wrong, why: reasons}
}

func (w walkthroughRun) planAttempt(ctx, reads context.Context, quiet *tfRun, name, dir, file string) planJudgment {
	err := quiet.step(ctx, name, dir, tfAction{operation: tfPlan, detailed: true, file: file})
	if reads.Err() != nil {
		return planJudgment{}
	}
	lines := strings.Split(strings.TrimSpace(readText(filepath.Join(quiet.dir, "steps"))), "\n")
	line := lines[len(lines)-1]
	if err != nil && line != name+" 2" {
		return commandJudgment(err, filepath.Join(quiet.dir, name+".log"))
	}
	return w.inspectPlan(reads, quiet, dir, file, err)
}

func (w walkthroughRun) inspectPlan(ctx context.Context, quiet *tfRun, dir, file string, planErr error) planJudgment {
	raw, err := quiet.output(dir, tfAction{operation: tfShow, file: file})
	if err != nil {
		return planJudgment{why: []string{fmt.Sprintf("the plan can't be read: %v", errors.Join(planErr, err))}}
	}
	plan, err := readSavedPlan(raw)
	if err != nil {
		return planJudgment{why: []string{err.Error()}}
	}
	var result planJudgment
	var faults []planFault
	for _, fault := range plan.faults(w.withClaim) {
		switch {
		case w.onClaim != nil && ofClaim(fault.address):
			result.claim = append(result.claim, fault.text())
		case w.onLandscape() && reorderedAddresses(fault):
			result.notes = append(result.notes, "the platform returned the hosts' addresses in another order in "+fault.address)
		default:
			faults = append(faults, fault)
		}
	}
	if len(faults) > 0 {
		result.found, result.why = w.lateFaults(ctx, plan, faults)
		if result.found != wrong {
			checks := w.lateRelationships(ctx, plan, faults)
			result.found = worst(result.found, checks.found)
			result.why = append(result.why, checks.why...)
		}
		return result
	}
	if missing := w.missingFromPlan(plan); len(missing) > 0 {
		result.why = []string{"the plan has no passing result for " + strings.Join(missing, ", ")}
		return result
	}
	if planErr != nil && !explainedExitTwo(plan, result) {
		result.why = []string{planErr.Error()}
		return result
	}
	result.found = right
	if w.onLandscape() {
		found, why, notes := w.checkFinal(ctx, plan)
		result.found, result.why = found, why
		result.notes = append(result.notes, notes...)
	}
	return result
}

func explainedExitTwo(plan savedPlan, result planJudgment) bool {
	return len(result.notes)+len(result.claim) > 0 || slices.ContainsFunc(plan.Resources, func(r plannedResource) bool { return r.does("read") })
}

func (w walkthroughRun) takeIn(ctx, reads context.Context, quiet *tfRun, dir, name string) (int, planJudgment) {
	const file = "refresh.tfplan"
	defer func() {
		if err := os.Remove(filepath.Join(dir, file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			quiet.o.warn("could not remove the saved refresh plan: %v", err)
		}
	}()
	log := filepath.Join(quiet.dir, name+"-plan.log")
	if err := quiet.step(ctx, name+"-plan", dir, tfAction{operation: tfPlan, refresh: true, file: file}); err != nil {
		result := commandJudgment(err, log)
		result.log = log
		return 0, result
	}
	result := w.inspectRefresh(reads, quiet, dir, file)
	result.log = log
	if result.found != right || reads.Err() != nil {
		return 0, result
	}
	if err := quiet.step(ctx, name, dir, tfAction{operation: tfApply, file: file}); err != nil {
		log = filepath.Join(quiet.dir, name+".log")
		result = commandJudgment(err, log)
		result.log = log
		return 0, result
	}
	return 1, result
}

func (w walkthroughRun) inspectRefresh(ctx context.Context, quiet *tfRun, dir, file string) planJudgment {
	raw, err := quiet.output(dir, tfAction{operation: tfShow, file: file})
	if err != nil {
		return planJudgment{why: []string{err.Error()}}
	}
	plan, err := readSavedPlan(raw)
	if err != nil {
		return planJudgment{why: []string{err.Error()}}
	}
	if missing := missingChecks(plan, expected(w.build).checks); len(missing) > 0 {
		return planJudgment{why: []string{"the refresh has no passing result for " + strings.Join(missing, ", ")}}
	}
	faults := slices.DeleteFunc(plan.faults(false), func(f planFault) bool {
		return w.onClaim != nil && ofClaim(f.address) || reorderedAddresses(f)
	})
	found, why := w.lateFaults(ctx, plan, faults)
	if found == right {
		why = nil
	}
	return planJudgment{found: found, why: why}
}

// lateFaults ranks the issues that prevent a clean plan and uses the most
// severe one.
func (w walkthroughRun) lateFaults(ctx context.Context, plan savedPlan, faults []planFault) (verdict, []string) {
	if !w.onLandscape() {
		return wrong, faultTexts(faults) // the fake reports everything at once
	}
	late := w.lateSnapshot(plan)
	pendingAt := map[string]bool{}
	found, why := right, []string{}
	for _, fault := range faults {
		if fault.drift == nil {
			continue
		}
		v, said := late.drift(ctx, *fault.drift)
		pendingAt[fault.address] = v == pending
		found, why = worst(found, v), append(why, said)
	}
	for _, fault := range faults {
		switch {
		case fault.drift != nil:
		case fault.output != nil:
			v, said := late.output(ctx, strings.TrimPrefix(fault.address, "output "), *fault.output)
			found, why = worst(found, v), append(why, said)
		case fault.update && pendingAt[fault.address]:
			v, said := late.capacityUpdate(plan, fault.address)
			found, why = worst(found, v), append(why, fault.text()+", "+said)
		default:
			found, why = wrong, append(why, fault.text())
		}
	}
	return found, why
}

// A late value can explain a corrective update to that value.
func (l lateValues) capacityUpdate(plan savedPlan, address string) (verdict, string) {
	for _, r := range plan.Resources {
		if r.Address != address {
			continue
		}
		kind := strings.TrimPrefix(r.Type, resourceName(""))
		for _, name := range r.changed() {
			if _, known := r.Change.After[name]; !known {
				continue
			}
			if l.attribute(kind, name) == nil {
				return wrong, name + " " + values(r.Change.After[name], r.Change.Before[name])
			}
			if name == "node_pool" {
				size := "node_count"
				if kind == "instance_group" {
					size = "size"
				}
				if said := poolConfigChange(object(r.Change.Before[name]), object(r.Change.After[name]), size); said != "" {
					return wrong, name + " " + said
				}
			}
		}
	}
	return pending, "which waits for the platform"
}

// lateReads stores the results of direct API reads used to verify values
// reported late. These reads bypass the provider.
type lateReads struct {
	access       func(ctx context.Context, cluster string) (server, ca string, err error)
	cluster      func(ctx context.Context, id string) (lateClusterState, error)
	vpcOwner     func(ctx context.Context, vpc string) (kind, uid string, err error)
	ownedVPCs    func(ctx context.Context, kind, uid string) ([]string, error)
	store        func(ctx context.Context, id string) (lateStore, error)
	hosts        func(ctx context.Context, group string) ([]lateHost, error)
	clusterHosts func(ctx context.Context, uid string) ([]lateHost, error)
	peerings     func(ctx context.Context, vpc string) ([]latePeeringRecord, error)
	pools        []k0rdent.ClusterTypeNodePool
	hostPool     string
}

type lateClusterState struct {
	UID, State   string
	NodeCount    *int64
	NodePools    []latePool
	ControlPlane struct {
		Endpoint *k0rdent.ClusterEndpoint
		Hosted   *struct{ State string }
	}
}

type latePool struct {
	ID        string
	NodeCount int
}

type latePeeringRecord struct{ ID, LocalVPC, RemoteVPC, State string }

type lateStore struct {
	Etag        string
	CapacityGiB int64
	ShareType   string
	Exports     []k0rdent.ExportLocation `json:"exportLocations"`
}

type lateHost struct {
	ID, Hostname, State, InstanceGroupID, ClusterUUID, NodePool string
	Health                                                      struct{ State string }
	Networks                                                    []struct {
		IPAddresses []string `json:"ipAddresses"`
	} `json:"networkConfiguration"`
}

type lateValues struct {
	land  *lateReads
	plan  savedPlan
	build map[string]bool
	final bool
}

func (w walkthroughRun) lateSnapshot(plan savedPlan) lateValues {
	land := *w.hw.land
	land.cluster = cachedRead(land.cluster)
	land.hosts = cachedRead(land.hosts)
	land.store = cachedRead(land.store)
	return lateValues{land: &land, plan: plan, build: w.build}
}

func cachedRead[T any](read func(context.Context, string) (T, error)) func(context.Context, string) (T, error) {
	type answer struct {
		value T
		err   error
	}
	cache := map[string]answer{}
	return func(ctx context.Context, id string) (T, error) {
		got, ok := cache[id]
		if !ok {
			got.value, got.err = read(ctx, id)
			cache[id] = got
		}
		return got.value, got.err
	}
}

func text(value any) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return s
}

func object(value any) map[string]any {
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func number(value any) int64 {
	switch n := value.(type) {
	case float64:
		if float64(int64(n)) != n {
			return -1
		}
		return int64(n)
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return -1
		}
		return i
	default:
		return -1
	}
}

// drift judges one resource that changed since the last apply. Every changed
// attribute has to be one that's checked here.
func (l lateValues) drift(ctx context.Context, r plannedResource) (verdict, string) {
	if !r.does("update") {
		return wrong, r.Address + " is gone"
	}
	found := right
	var why []string
	for _, name := range r.changed() {
		v, said := wrong, "changed by itself, "+values(r.Change.After[name], r.Change.Before[name])
		if check := l.attribute(strings.TrimPrefix(r.Type, resourceName("")), name); check != nil {
			v, said = check(ctx, r.Change.Before, r.Change.After)
		}
		found, why = worst(found, v), append(why, name+" "+said)
	}
	return found, r.Address + " drifted: " + strings.Join(why, ", ")
}

type attributeCheck func(ctx context.Context, before, after map[string]any) (verdict, string)

func (l lateValues) attribute(resource, name string) attributeCheck {
	switch resource + "." + name {
	case "kubernetes_cluster.api_endpoint", "kubernetes_cluster.cluster_ca_certificate":
		return l.accessValue(name)
	case "kubernetes_cluster.vpc":
		return l.ownVPC("cluster")
	case "instance_group.vpc":
		return l.ownVPC("instance_group")
	case "kubernetes_cluster.node_count":
		return l.nodeCount
	case "kubernetes_cluster.node_pool":
		return l.poolCounts("cluster", "node_count")
	case "instance_group.node_pool":
		return l.poolCounts("instance_group", "size")
	case "kubernetes_cluster.state", "instance_group.state", "vpc_peering.state", "file_store.state":
		return func(_ context.Context, _, after map[string]any) (verdict, string) {
			return finished(text(after["state"]))
		}
	case "file_store.etag", "file_store.export_locations", "file_store.preferred_export_location":
		return l.storeValue(name)
	case "file_store.consumer_status":
		return l.grants
	default:
		return nil
	}
}

func values(have, want any) string { return fmt.Sprintf("has %v, want %v", have, want) }

func sameValue(have, want any, mismatch verdict) (verdict, string) {
	if reflect.DeepEqual(have, want) {
		return right, values(have, want)
	}
	return mismatch, values(have, want)
}

func finished(state string) (verdict, string) { return sameValue(state, "active", pending) }

func caDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:6])
}

func certificates(value string) []string {
	var certs []string
	for rest := []byte(value); len(rest) > 0; {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			certs = append(certs, string(block.Bytes))
		}
		rest = next
	}
	return slices.Compact(slices.Sorted(slices.Values(certs)))
}

// sharesCA says whether two bundles have a certificate in common. The cluster's
// credentials can carry fewer than the platform reports.
func sharesCA(have, want string) bool {
	certs := certificates(want)
	return sameCA(have, want) || slices.ContainsFunc(certificates(have), func(cert string) bool { return slices.Contains(certs, cert) })
}

func sameCA(have, want string) bool {
	a, b := certificates(have), certificates(want)
	if len(a)+len(b) > 0 {
		return slices.Equal(a, b)
	}
	withoutSpace := func(value string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, value)
	}
	return withoutSpace(have) == withoutSpace(want)
}

func (c lateClusterState) endpoint(name string) string {
	endpoint := c.ControlPlane.Endpoint
	if endpoint == nil {
		return ""
	}
	if name == "cluster_ca_certificate" {
		return pointed(endpoint.CaCertificate)
	}
	return pointed(endpoint.Url)
}

func checkEndpoint(name, have, want string) (verdict, string) {
	found, said := sameValue(have, want, wrong)
	if name == "cluster_ca_certificate" {
		said = values(caDigest(have), caDigest(want))
		if sameCA(have, want) {
			return right, said
		}
	}
	if have == "" && want != "" {
		return pending, said
	}
	return found, said
}

func (l lateValues) accessValue(name string) attributeCheck {
	return func(ctx context.Context, before, after map[string]any) (verdict, string) {
		cluster, err := l.land.cluster(ctx, text(after["id"]))
		have, want := text(after[name]), cluster.endpoint(name)
		if err != nil {
			if name == "cluster_ca_certificate" {
				have = caDigest(have)
			}
			return pending, values(have, "cluster's answer")
		}
		if v, said := checkEndpoint(name, text(before[name]), want); v == wrong {
			return wrong, said
		}
		return checkEndpoint(name, have, want)
	}
}

func (l lateValues) ownVPC(kind string) attributeCheck {
	return func(ctx context.Context, before, after map[string]any) (verdict, string) {
		uid, have := text(after["uid"]), text(after["vpc"])
		list, err := l.land.ownedVPCs(ctx, kind, uid)
		want := ""
		if len(list) > 0 {
			want = slices.Min(list)
		}
		for _, id := range []string{text(before["vpc"]), have} {
			if other := l.otherVPCOwner(ctx, list, id, kind, uid); other != "" {
				return wrong, values(id+" owned by "+other, want+" owned by "+kind+"/"+uid)
			}
		}
		if err != nil || want == "" {
			return pending, values(have, "lowest VPC of "+kind+"/"+uid)
		}
		return sameValue(have, want, pending)
	}
}

func (l lateValues) otherVPCOwner(ctx context.Context, owned []string, id, kind, uid string) string {
	if id == "" || slices.Contains(owned, id) {
		return ""
	}
	gotKind, gotUID, err := l.land.vpcOwner(ctx, id)
	if err != nil || gotKind == "" || gotUID == "" || (gotKind == kind && gotUID == uid) {
		return ""
	}
	return gotKind + "/" + gotUID
}

func (l lateValues) layout(kind string) map[string]int {
	pools := l.land.pools
	counts, _ := baselinePools(pools)
	workers := object(l.plan.Variables["worker_counts"].Value)
	checks := object(l.plan.Variables["pool_check_counts"].Value)
	for _, pool := range pools {
		id := pool.Id
		if kind == "instance_group" {
			counts[id] = hostPoolCount(pool, l.land.hostPool)
			if n := number(workers[id]); id == l.land.hostPool && n >= 0 {
				counts[id] = max(1, int(n))
			}
		} else if n := number(checks[id]); n >= 0 {
			counts[id] = int(n)
		} else if n := number(workers[id]); pool.Role == k0rdent.NodePoolRoleWorker && n >= 0 {
			counts[id] = int(n)
		}
	}
	return counts
}

func totalPools(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}

func (l lateValues) nodeCount(ctx context.Context, _, after map[string]any) (verdict, string) {
	have, want := number(after["node_count"]), int64(totalPools(l.layout("cluster")))
	found, said := sameValue(have, want, pending)
	platform, err := l.land.cluster(ctx, text(after["id"]))
	if err != nil || platform.NodeCount == nil {
		return pending, said + ", want the cluster's count too"
	}
	v, second := sameValue(*platform.NodeCount, want, pending)
	return worst(found, v), said + ", platform " + second
}

func (l lateValues) poolCounts(kind, size string) attributeCheck {
	return func(_ context.Context, before, after map[string]any) (verdict, string) {
		was, is := object(before["node_pool"]), object(after["node_pool"])
		if before != nil {
			if said := poolConfigChange(was, is, size); said != "" {
				return wrong, said
			}
		}
		want := l.configuredPools(kind, is)
		nodes := l.layout(kind)
		found := right
		var why []string
		for _, id := range slices.Sorted(maps.Keys(want)) {
			count, known := nodes[id]
			if !known {
				return wrong, values(id, slices.Sorted(maps.Keys(nodes)))
			}
			v, said := sameValue(number(object(is[id])[size]), int64(count), pending)
			found, why = worst(found, v), append(why, "node_pool."+id+"."+size+" "+said)
		}
		return found, strings.Join(why, ", ")
	}
}

func (l lateValues) configuredPools(kind string, state map[string]any) map[string]bool {
	pools := map[string]bool{}
	for id := range state {
		pools[id] = true
	}
	if kind == "instance_group" {
		pools[l.land.hostPool] = true
		return pools
	}
	workers := object(l.plan.Variables["worker_counts"].Value)
	for id := range object(l.plan.Variables["pool_check_counts"].Value) {
		pools[id] = true
	}
	first := true
	for _, pool := range l.land.pools {
		if pool.Role != k0rdent.NodePoolRoleWorker {
			continue
		}
		count := number(workers[pool.Id])
		if count < 0 {
			count = int64(poolMinimum(pool))
		}
		if first || count > 0 {
			pools[pool.Id] = true
		}
		first = false
	}
	return pools
}

func poolConfigChange(was, is map[string]any, size string) string {
	if !slices.Equal(slices.Sorted(maps.Keys(was)), slices.Sorted(maps.Keys(is))) {
		return values(slices.Sorted(maps.Keys(is)), slices.Sorted(maps.Keys(was)))
	}
	for _, id := range slices.Sorted(maps.Keys(was)) {
		a, b := maps.Clone(object(was[id])), maps.Clone(object(is[id]))
		delete(a, size)
		delete(b, size)
		if !reflect.DeepEqual(a, b) {
			return id + " " + values(b, a)
		}
	}
	return ""
}

func (l lateValues) storeValue(name string) attributeCheck {
	return func(ctx context.Context, _, after map[string]any) (verdict, string) {
		store, err := l.land.store(ctx, text(after["id"]))
		have := after[name]
		if err != nil {
			return pending, values(have, "store's answer")
		}
		if name == "etag" {
			return sameValue(text(have), store.Etag, pending)
		}
		return storeExports(name, have, store.Exports)
	}
}

func storeExports(name string, have any, published []k0rdent.ExportLocation) (verdict, string) {
	locations, preferred := filestore.FromWire(k0rdent.FileStore{ExportLocations: &published}).Exports()
	if name == "preferred_export_location" {
		locations = nil
		if preferred != nil {
			locations = []k0rdent.ExportLocation{*preferred}
		}
	}
	var want []string
	for _, export := range locations {
		want = append(want, pointed(export.Server)+":"+pointed(export.Path))
	}
	var got []string
	add := func(value any) {
		export := object(value)
		if text(export["server"]) != "" || text(export["path"]) != "" {
			got = append(got, text(export["server"])+":"+text(export["path"]))
		}
	}
	if name == "preferred_export_location" {
		add(have)
	} else if exports, ok := have.([]any); ok {
		for _, export := range exports {
			add(export)
		}
	}
	for _, target := range got {
		if !slices.Contains(want, target) {
			return wrong, values(got, want)
		}
	}
	if slices.Equal(sortedStrings(got), sortedStrings(want)) {
		return right, values(got, want)
	}
	return pending, values(got, want)
}

func sortedStrings(values []string) []string { return slices.Sorted(slices.Values(values)) }

func (l lateValues) grants(ctx context.Context, _, after map[string]any) (verdict, string) {
	consumers, status := object(after["consumers"]), object(after["consumer_status"])
	found := right
	var why []string
	for _, group := range slices.Sorted(maps.Keys(status)) {
		if _, own := consumers[group]; !own {
			return wrong, values(slices.Sorted(maps.Keys(status)), slices.Sorted(maps.Keys(consumers)))
		}
	}
	for _, group := range slices.Sorted(maps.Keys(consumers)) {
		grant := object(status[group])
		v, said := finished(text(grant["state"]))
		found, why = worst(found, v), append(why, group+".state "+said)
		v, said = l.grantAddresses(ctx, group, grant["resolved_addresses"])
		found, why = worst(found, v), append(why, group+".resolved_addresses "+said)
	}
	return found, strings.Join(why, ", ")
}

func (l lateValues) grantAddresses(ctx context.Context, group string, value any) (verdict, string) {
	hosts, err := l.land.hosts(ctx, group)
	granted := stringList(value)
	if err != nil {
		return pending, values(granted, "addresses of "+group)
	}
	own := addressesOf(hosts)
	for _, address := range granted {
		if !slices.Contains(own, address) {
			return wrong, values(granted, own)
		}
	}
	if len(granted) == 0 {
		return pending, values(granted, own)
	}
	return right, values(granted, own)
}

func addressesOf(hosts []lateHost) []string {
	var all []string
	for _, host := range hosts {
		for _, network := range host.Networks {
			all = append(all, network.IPAddresses...)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(all)))
}

// lateReads makes those reads from the platform's API.
func (hw *hwRun) lateReads(pools []k0rdent.ClusterTypeNodePool) (*lateReads, error) {
	// Each second read already has the settlement deadline on its context.
	api, err := client(hw.endpoint, k0rdent.NewServiceAccountCredential(hw.clientID, hw.secret, nil), k0rdent.WithTimeout(0))
	if err != nil {
		return nil, err
	}
	region, project := hw.region, hw.project
	return &lateReads{
		pools: pools, hostPool: hw.hostPool,
		access: func(ctx context.Context, id string) (string, string, error) {
			raw, err := get(ctx, func(ctx context.Context) (*http.Response, error) {
				return api.GetClusterKubeconfig(ctx, region, project, id)
			})
			if answer, ok := errors.AsType[*k0rdent.APIError](err); ok {
				return "", "", fail("HTTP %d for the cluster's credentials", answer.StatusCode)
			} else if err != nil {
				return "", "", errors.New("no answer for the cluster's credentials")
			}
			return clusterAccess(raw)
		},
		cluster: func(ctx context.Context, id string) (lateClusterState, error) {
			var cluster lateClusterState
			err := getInto(ctx, &cluster, func(ctx context.Context) (*http.Response, error) {
				return api.GetCluster(ctx, region, project, id, nil)
			})
			return cluster, err
		},
		vpcOwner: func(ctx context.Context, id string) (string, string, error) {
			var vpc struct{ OwnerKind, OwnerID string }
			err := getInto(ctx, &vpc, func(ctx context.Context) (*http.Response, error) { return api.GetVPC(ctx, region, project, id) })
			return vpc.OwnerKind, vpc.OwnerID, err
		},
		ownedVPCs: func(ctx context.Context, kind, uid string) ([]string, error) {
			return readOwnedVPCs(ctx, api, region, project, kind, uid)
		},
		store: func(ctx context.Context, id string) (lateStore, error) {
			var store lateStore
			err := getInto(ctx, &store, func(ctx context.Context) (*http.Response, error) {
				return api.GetFileStore(ctx, region, project, id)
			})
			return store, err
		},
		hosts: func(ctx context.Context, group string) ([]lateHost, error) {
			all, err := readLateHosts(ctx, api, region, project, "", nil)
			return slices.DeleteFunc(all, func(h lateHost) bool { return h.InstanceGroupID != group }), err
		},
		clusterHosts: func(ctx context.Context, uid string) ([]lateHost, error) {
			id, err := uuid.Parse(uid)
			if err != nil {
				return nil, err
			}
			return readLateHosts(ctx, api, region, project, uid, &id)
		},
		peerings: func(ctx context.Context, vpc string) ([]latePeeringRecord, error) {
			return latePages(func(token *string) ([]latePeeringRecord, string, error) {
				var page struct {
					Peerings      []latePeeringRecord
					NextPageToken string
				}
				err := getInto(ctx, &page, func(ctx context.Context) (*http.Response, error) {
					return api.ListVPCPeerings(ctx, region, project, vpc, &k0rdent.ListVPCPeeringsParams{PageToken: token})
				})
				return page.Peerings, page.NextPageToken, err
			})
		},
	}, nil
}

func readLateHosts(ctx context.Context, api *k0rdent.ClientWithResponses, region, project, cluster string, uid *uuid.UUID) ([]lateHost, error) {
	hosts, err := latePages(func(token *string) ([]lateHost, string, error) {
		var page struct {
			Instances     []lateHost
			NextPageToken string
		}
		err := getInto(ctx, &page, func(ctx context.Context) (*http.Response, error) {
			return api.ListInstances(ctx, region, project, &k0rdent.ListInstancesParams{ClusterUuid: uid, PageToken: token})
		})
		return page.Instances, page.NextPageToken, err
	})
	return slices.DeleteFunc(hosts, func(h lateHost) bool { return h.ClusterUUID != cluster }), err
}

func readOwnedVPCs(ctx context.Context, api *k0rdent.ClientWithResponses, region, project, kind, uid string) ([]string, error) {
	id, err := uuid.Parse(uid)
	if err != nil {
		return nil, err
	}
	ownerKind := k0rdent.ListVPCsParamsOwnerKind(kind)
	rows, err := listAll(ctx, "vpcs", func(ctx context.Context, offset int) (*http.Response, error) {
		off, limit, pageErr := pageOf(offset)
		if pageErr != nil {
			return nil, pageErr
		}
		return api.ListVPCs(ctx, region, project, &k0rdent.ListVPCsParams{
			OwnerKind: &ownerKind, OwnerId: &id, Offset: off, Limit: limit,
		})
	})
	var ids []string
	for _, row := range rows {
		if id := text(row["id"]); row["ownerKind"] == kind && row["ownerId"] == uid && id != "" {
			ids = append(ids, id)
		}
	}
	return ids, err
}

func latePages[T any](read func(*string) ([]T, string, error)) ([]T, error) {
	var all []T
	var token *string
	for range 100 {
		page, next, err := read(token)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		token = &next
	}
	return nil, errors.New("the platform's list has no end")
}

func pointed[T any](p *T) (value T) {
	if p != nil {
		return *p
	}
	return value
}

func getInto(ctx context.Context, into any, call func(context.Context) (*http.Response, error)) error {
	raw, err := get(ctx, call)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// clusterAccess reads the address and the CA out of a cluster's credentials,
// and never puts any of it in an error.
func clusterAccess(raw []byte) (server, ca string, err error) {
	var config struct {
		Clusters []struct {
			Cluster struct {
				Server string `yaml:"server"`
				CA     string `yaml:"certificate-authority-data"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
	}
	if yaml.Unmarshal(raw, &config) != nil || len(config.Clusters) != 1 {
		return "", "", errors.New("the cluster's credentials don't name one cluster")
	}
	cluster := config.Clusters[0].Cluster
	pem, err := base64.StdEncoding.DecodeString(cluster.CA)
	if err != nil {
		return "", "", errors.New("the cluster's credentials hold no readable CA")
	}
	return cluster.Server, string(pem), nil
}
