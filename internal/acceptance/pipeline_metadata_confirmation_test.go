package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	metadataDrift       = "out-of-band-change"
	metadataObserved    = "observed-out-of-band"
	metadataRetry       = "resume-identity-retry"
	metadataSentMessage = "The metadata update was sent. Nothing more was written. Plan again."
)

func pipelineFailedResumeIdentity(t *testing.T, drift bool) {
	p := newPipelineRun(t, "resume-foreign", false)
	defer p.verifyBackend()
	uid := p.keepMetadataResume()
	p.requireForeignMetadataUID(uid)
	observed, lifecycle, planReads := neverSettles, "failed", 2
	applyReads := []pipelineRequest{p.metadataRead(http.StatusOK), p.metadataRead(http.StatusOK)}
	if drift {
		observed, lifecycle, planReads = metadataDrift, "creating", 1
		applyReads = applyReads[:1]
	}
	p.editReads(func(row map[string]any) int {
		row["displayName"] = observed
		if !drift {
			row["state"], row["stateReason"] = "failed", "RESERVATION_FAILED"
		}
		return http.StatusOK
	})
	p.planHeldMetadata(metadataRetry, uid, observed, neverSettles, planReads)
	p.editReads(func(row map[string]any) int {
		row["uid"], row["displayName"] = pipelineForeignUID, observed
		return readyClusterRead(row)
	})
	defer p.editReads(nil)
	out := p.refuseMetadata(metadataRetry, "foreign UID during resume", applyReads...)
	if drift {
		p.requireForeignRefusal(out, uid, "preflight")
	}
	p.requireMetadataState(uid, lifecycle, observed)
	p.requireCreates(1)
}

func pipelineFailedResumeDrift(t *testing.T) {
	p := newPipelineRun(t, "resume-drift", false)
	defer p.verifyBackend()
	uid := p.keepMetadataResume()
	p.editReads(showMetadataDisplay(metadataDrift))
	p.planHeldMetadata(metadataRetry, uid, metadataDrift, neverSettles, 1)
	patched := false
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPatch, p.path, http.StatusOK) {
			patched = true
		}
		return editClusterRead(resp, p.path, func(row map[string]any) int {
			if !patched {
				row["displayName"] = metadataDrift
			}
			return readyClusterRead(row)
		})
	})
	defer p.editReads(nil)
	start := p.recorder.mark()
	p.apply(metadataRetry)
	ok := p.metadataRead(http.StatusOK)
	p.requireWrites(start, "same-UID drift", p.metadataPatch())
	// The stopped create must recover first. Preflight, the poll, projection
	// and UID confirmation precede the final ownership check.
	p.requireMetadataTraffic(start, "same-UID drift", ok, ok, ok, ok, ok, p.metadataPatch(), ok, ok, ok)
	p.editReads(nil)
	p.checkDisplay(uid, neverSettles)
	p.requireCreates(1)
}

func pipelineUpdateTagIdentity(t *testing.T) {
	p := newPipelineRun(t, "tag-identity", false)
	defer p.verifyBackend()
	p.configureMetadataTags()
	uid := p.create(true)
	p.requireForeignMetadataUID(uid)
	p.editReads(func(row map[string]any) int {
		tags := asObject(row["tags"])
		if tags == nil {
			tags = map[string]any{}
			row["tags"] = tags
		}
		tags["owner"] = "drifted"
		return http.StatusOK
	})
	const label = "update-tag-identity"
	before, after := p.planHeldMetadata(label, uid, p.name, p.name, 1)
	if metadataOwner(before["tags"]) != "drifted" || metadataOwner(after["tags"]) != "desired" {
		t.Fatalf("saved tag change = %v -> %v, want owner drifted -> desired", before["tags"], after["tags"])
	}
	p.editReads(func(row map[string]any) int {
		row["uid"] = pipelineForeignUID
		return http.StatusOK
	})
	defer p.editReads(nil)
	out := p.refuseMetadata(label, "foreign UID at tag preflight", p.metadataRead(http.StatusOK))
	p.requireForeignRefusal(out, uid, "preflight")
	row := p.requireMetadataState(uid, "active", p.name)
	if got := row.attributes.Tags["owner"]; got != "drifted" {
		t.Fatalf("state tag owner = %q, want drifted", got)
	}
	p.editReads(nil)
	if got := p.observe().Tags["owner"]; got != "desired" {
		t.Fatalf("platform tag owner = %q, want desired", got)
	}
	p.requireCreates(1)
}

func pipelineUpdateReadError(t *testing.T, nth int) {
	p := newPipelineRun(t, "metadata-403", false)
	defer p.verifyBackend()
	uid := p.create(true)
	p.editReads(showMetadataDisplay(metadataDrift))
	const label = "update-read-error"
	p.planHeldMetadata(label, uid, metadataDrift, p.name, 1)
	p.editMetadataReads(nth, http.StatusForbidden, func(_ int, row map[string]any) {
		row["displayName"] = metadataDrift
	})
	defer p.editReads(nil)
	start := p.recorder.mark()
	out := p.applyExpect(label, 1)
	if nth == 1 {
		p.requireNoWrites(start, "refused metadata preflight")
		p.requireMetadataTraffic(start, "refused metadata preflight", p.metadataRead(http.StatusForbidden))
		mustSay(t, label, out, "read the cluster before updating it")
		mustNotSay(t, label, out, "The metadata update was sent", "confirm the cluster state")
	} else {
		p.requireWrites(start, "refused metadata confirmation", p.metadataPatch())
		p.requireMetadataTraffic(start, "refused metadata confirmation", p.metadataRead(http.StatusOK), p.metadataRead(http.StatusOK), p.metadataPatch(), p.metadataRead(http.StatusForbidden))
		mustSay(t, label, out, metadataSentMessage, "confirm the cluster state")
		mustNotSay(t, label, out, "read the cluster before updating it")
	}
	mustSay(t, label, out, "403", "fixture: refused")
	mustNotSay(t, label, out, "Value Conversion Error", "always an error in the provider")
	p.requireMetadataState(uid, "active", metadataDrift)
	p.requireCreates(1)
}

func pipelineResumeConfirmRefusal(t *testing.T, status int) {
	p := newPipelineRun(t, "resume-confirm", false)
	defer p.verifyBackend()
	uid := p.keepTimedOutPipelineCreate("resume-confirm-initial", "2s").UID
	p.requireForeignMetadataUID(uid)
	p.editReads(showMetadataDisplay(metadataObserved))
	const label = "resume-confirm"
	p.planHeldMetadata(label, uid, metadataObserved, neverSettles, 1)
	p.editMetadataReads(4, status, func(n int, row map[string]any) {
		row["displayName"] = metadataObserved
		if n >= 2 {
			readyClusterRead(row)
		}
		if n >= 4 && status == http.StatusOK {
			row["uid"] = pipelineForeignUID
		}
	})
	defer p.editReads(nil)
	ok := p.metadataRead(http.StatusOK)
	out := p.refuseMetadata(label, "refused metadata confirm", ok, ok, ok, p.metadataRead(status))
	if status == http.StatusOK {
		p.requireForeignRefusal(out, uid, "confirmation")
	}
	p.requireMetadataState(uid, "active", metadataObserved)
	p.requireCreates(1)
}

func pipelineMetadataReadErrorAfterWrite(t *testing.T) {
	p := newPipelineRun(t, "metadata-after-write", false)
	defer p.verifyBackend()
	uid := p.create(true)
	p.editReads(showMetadataDisplay(metadataObserved))
	const label = "metadata-read-error"
	p.planHeldMetadata(label, uid, metadataObserved, p.name, 1)
	p.editMetadataReads(4, http.StatusForbidden, func(n int, row map[string]any) {
		if n <= 2 {
			row["displayName"] = metadataObserved
		}
	})
	defer p.editReads(nil)
	start := p.recorder.mark()
	out := p.applyExpect(label, 1)
	ok := p.metadataRead(http.StatusOK)
	p.requireMetadataTraffic(start, "metadata read error after write", ok, ok, p.metadataPatch(), ok, p.metadataRead(http.StatusForbidden))
	p.requireWrites(start, "metadata read error after write", p.metadataPatch())
	mustSay(t, label, out, "The cluster did not settle after the change", "403", "fixture: refused")
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if got := strings.Count(flat, metadataSentMessage); got != 1 || strings.Count(flat, "The metadata update was sent") != 1 {
		t.Fatalf("after-write diagnostic said what was sent %d times, want 1:\n%s", got, out)
	}
	p.editReads(nil)
	p.checkDisplay(uid, p.name)
	p.finishFailedIdentity(uid)
}

func (p *pipelineRun) keepMetadataResume() string {
	p.t.Helper()
	p.addEnv("TF_VAR_display_name", neverSettles)
	uid := p.keepUnconfirmedCreate("resume-identity-initial", forbidNthRead(1, ""))
	p.requireMetadataState(uid, "creating", neverSettles)
	return uid
}

func (p *pipelineRun) configureMetadataTags() {
	p.t.Helper()
	path := filepath.Join(p.dir, "main.tf")
	config, err := os.ReadFile(path)
	if err != nil {
		p.t.Fatal(err)
	}
	const anchor = "  adopt_only        = var.adopt_only\n"
	if strings.Count(string(config), anchor) != 1 {
		p.t.Fatal("couldn't locate the cluster resource's adopt_only setting")
	}
	writeFile(p.t, path, strings.Replace(string(config), anchor, anchor+"  tags              = { owner = \"desired\" }\n", 1))
}

func metadataOwner(tags any) any {
	return asObject(tags)["owner"]
}

func showMetadataDisplay(display string) func(map[string]any) int {
	return func(row map[string]any) int {
		row["displayName"] = display
		return http.StatusOK
	}
}

func (p *pipelineRun) editMetadataReads(nth, status int, edit func(int, map[string]any)) {
	reads := 0
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if !pipelineResponseIs(resp, http.MethodGet, p.path, http.StatusOK) {
			return nil
		}
		reads++
		if status == http.StatusForbidden && reads == nth {
			return pipelineFixtureError(resp, status, "PERMISSION_DENIED", "fixture: refused")
		}
		if status == http.StatusNotFound && reads >= nth {
			return pipelineFixtureError(resp, status, "NOT_FOUND", "fixture: gone")
		}
		return editPipelineResponseBody(resp, func(row map[string]any) { edit(reads, row) })
	})
}

func (p *pipelineRun) planHeldMetadata(label, uid, observed, configured string, reads int) (before, after map[string]any) {
	p.t.Helper()
	start := p.recorder.mark()
	_, plan := p.plan(label, 0)
	p.requireActions(label, plan, "update")
	change := p.failedKeyedChange(plan).Change
	before = asObject(change.Before)
	after = asObject(change.After)
	if before["uid"] != uid || before["display_name"] != observed || after["display_name"] != configured {
		p.t.Fatalf("saved metadata change for UID %q: display %q -> %q, want UID %q: %q -> %q",
			before["uid"], before["display_name"], after["display_name"], uid, observed, configured)
	}
	p.requireNoWrites(start, label+" plan")
	p.requireMetadataTraffic(start, label+" plan", slices.Repeat([]pipelineRequest{p.metadataRead(http.StatusOK)}, reads)...)
	return before, after
}

func (p *pipelineRun) refuseMetadata(label, step string, reads ...pipelineRequest) string {
	p.t.Helper()
	start := p.recorder.mark()
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", label+".tfplan")
	p.requireNoWrites(start, step)
	p.requireMetadataTraffic(start, step, reads...)
	p.checkFailedApply(label, out, code, 1)
	mustSay(p.t, step, out, "Could not confirm the cluster's identity", "Nothing was written. Plan again")
	return out
}

func (p *pipelineRun) requireForeignRefusal(out, uid, phase string) {
	p.t.Helper()
	mustSay(p.t, "foreign UID refusal", out, "update "+phase+" returned UID", pipelineForeignUID, uid)
	if phase == "confirmation" {
		mustNotSay(p.t, "foreign UID refusal", out, "update preflight returned UID")
	} else {
		mustNotSay(p.t, "foreign UID refusal", out, "update confirmation returned UID")
	}
}

func (p *pipelineRun) requireForeignMetadataUID(uid string) {
	p.t.Helper()
	if uid == "" || uid == pipelineForeignUID {
		p.t.Fatalf("fixture needs a nonempty held UID distinct from %q, got %q", pipelineForeignUID, uid)
	}
}

func (p *pipelineRun) requireMetadataState(uid, lifecycle, observed string) pipelineStateRow {
	p.t.Helper()
	row := p.checkState(uid, lifecycle, true)
	if got := row.attributes.DisplayName; got != observed {
		p.t.Fatalf("state display name = %q, want %q for held UID %s", got, observed, uid)
	}
	p.t.Logf("held state: UID %s, lifecycle %s, display name %q", uid, lifecycle, observed)
	return row
}

func (p *pipelineRun) metadataRead(status int) pipelineRequest {
	return pipelineRequest{method: http.MethodGet, path: p.path, status: status}
}

func (p *pipelineRun) metadataPatch() pipelineRequest {
	return pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK}
}

func (p *pipelineRun) requireMetadataTraffic(start int, step string, want ...pipelineRequest) {
	p.t.Helper()
	var got []pipelineRequest
	for _, row := range p.recorder.snapshot()[start:] {
		if row.path == p.path {
			got = append(got, row)
		}
	}
	if !slices.Equal(got, want) {
		p.t.Fatalf("%s object requests: got %d, want %d\ngot:  %v\nwant: %v", step, len(got), len(want), got, want)
	}
	p.t.Logf("%s object requests: %v", step, got)
}
