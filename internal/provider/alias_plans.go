package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	slashpath "path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// Each alias has a separate plugin process. Publish its facts before looking
// for a peer, so whichever plan comes second can see the other. The facts
// belong to one CLI invocation, including its apply.
type aliasPlanKey struct{}
type aliasResourceKindKey struct{}

// A resource's ModifyPlan can't see replacement requirements set by schema plan modifiers.
// Keep the prior row for the protocol response, which sees both sources.
type aliasPlanRow struct {
	meta *Meta
	row  heldRow
}

func (m *Meta) rememberAliasRow(ctx context.Context, row heldRow, going goingRow) {
	m.plannedIDs.remember(row.uid, going)
	if p, ok := ctx.Value(aliasPlanKey{}).(*aliasPlanRow); ok {
		p.meta, p.row = m, row
	}
}

func (p *aliasPlanRow) warnReplacement(ctx context.Context, resp *tfprotov6.PlanResourceChangeResponse) {
	if p.meta == nil || len(resp.RequiresReplace) == 0 || hasProtocolError(resp.Diagnostics) {
		return
	}
	prior, met := p.meta.plannedIDs.remembered(p.row.uid)
	if !met {
		return
	}
	prior.replaced = true
	p.meta.plannedIDs.remember(p.row.uid, prior)
	if p.meta.aliasPlan(ctx, p.row.uid, p.row.plannedID, aliasReplaces, aliasKeeps) != 0 {
		resp.Diagnostics = append(resp.Diagnostics, &tfprotov6.Diagnostic{
			Severity:  tfprotov6.DiagnosticSeverityWarning,
			Summary:   aliasReplacementSummary,
			Detail:    aliasReplacementDetail(p.row),
			Attribute: tftypes.NewAttributePath().WithAttributeName("id"),
		})
	}
}

type aliasPlan byte

const (
	aliasKeeps         aliasPlan = 'k'
	aliasDrops         aliasPlan = 'd'
	aliasAdopts        aliasPlan = 'a'
	aliasAdoptsUnknown aliasPlan = 'u'
	aliasGivesUp       aliasPlan = 'g'
	aliasLateCreate    aliasPlan = 'l'
	aliasReads         aliasPlan = 'r'
	aliasReadAgain     aliasPlan = 'm'
	aliasReplaces      aliasPlan = 'x'
	aliasResolving     aliasPlan = 's'
)

var openAliasPlans = sync.OnceValue(func() *os.Root {
	command := thisCommand()
	if command == "" || parentCommandStart() == "" {
		return nil
	}
	dir := filepath.Join(os.TempDir(), "k0rdent-plans-"+strconv.Itoa(os.Getuid()))
	if root := openAliasPlanDir(dir, command); root != nil {
		return root
	}
	return openAliasPlanDir(dir+"-private", command)
})

func openAliasPlanDir(dir, command string) *os.Root {
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil
	}
	if err := root.Mkdir(command, 0o700); err == nil {
		expireAliasPlans(root, command)
	} else if !os.IsExist(err) {
		_ = root.Close()
		return nil
	}
	return root
}

// Processes can stop in any order, including with SIGKILL. Leave the facts
// available to their peers, then expire old invocations as new ones arrive.
func expireAliasPlans(root *os.Root, command string) {
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		slog.Debug("could not list all alias plan directories for cleanup", "error", err)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == command {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			if err := root.RemoveAll(entry.Name()); err != nil {
				slog.Debug("could not expire an alias plan directory", "error", err)
			}
		}
	}
}

func aliasDigest(parts ...string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", parts))
	return hex.EncodeToString(sum[:])
}

func (m *Meta) aliasObject(uid, kind string) (*os.Root, string) {
	root := openAliasPlans()
	if root == nil {
		return nil, ""
	}
	object := aliasDigest(strings.TrimRight(m.Endpoint, "/"), kind, uid)
	dir := slashpath.Join(m.command, object)
	if err := root.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return nil, ""
	}
	return root, dir
}

func stampAliasFact(root *os.Root, dir string, report aliasPlan, pid, place string) bool {
	if root == nil {
		return false
	}
	marker, err := root.OpenFile(slashpath.Join(dir, fmt.Sprintf("%c-%s-%s", report, pid, place)), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	_ = marker.Close()
	return true
}

func (m *Meta) aliasRead(ctx context.Context, uid string, reads int) {
	if kind, marked := ctx.Value(aliasResourceKindKey{}).(string); marked && m.command != "" {
		root, dir := m.aliasObject(uid, kind)
		pid := strconv.Itoa(os.Getpid())
		if reads > 1 {
			stampAliasFact(root, dir, aliasReadAgain, pid, "")
		}
		stampAliasFact(root, dir, aliasReads, pid, "")
	}
}

func (m *Meta) aliasPlan(ctx context.Context, uid string, at plannedID, report aliasPlan, wants ...aliasPlan) aliasPlan {
	if ctx.Value(aliasPlanKey{}) == nil || m.command == "" {
		return 0
	}
	place := aliasDigest(at.region, at.project, at.parent, at.id)
	root, dir := m.aliasObject(uid, at.kind)
	if root == nil {
		return 0
	}
	pid := strconv.Itoa(os.Getpid())
	if !stampAliasFact(root, dir, report, pid, place) {
		tflog.Debug(ctx, "could not publish an alias plan fact")
	}
	return readAliasPlan(ctx, root.FS(), dir, pid, place, wants)
}

func readAliasPlan(ctx context.Context, files fs.FS, dir, pid, place string, wants []aliasPlan) aliasPlan {
	peers, err := fs.ReadDir(files, dir)
	reads := countAliasReads(peers)
	if err != nil {
		tflog.Debug(ctx, "could not list all alias plan facts", map[string]any{nameError: redactDiagnosticText(err.Error())})
		// Missing entries can hide a read. Two reads already establish that
		// more than one process refreshed this object.
		if reads < 2 {
			return 0
		}
	}
	return matchingAliasPlan(files, dir, peers, pid, place, reads == 1, wants)
}

func matchingAliasPlan(files fs.FS, dir string, peers []fs.DirEntry, pid, place string, oneRead bool, wants []aliasPlan) aliasPlan {
	for _, want := range wants {
		samePlace := want == aliasDrops || want == aliasKeeps || want == aliasReplaces
		if samePlace && oneRead {
			continue
		}
		prefix := string(want) + "-"
		for _, peer := range peers {
			match, ok := strings.CutPrefix(peer.Name(), prefix)
			other, otherPlace, valid := strings.Cut(match, "-")
			if !ok || !valid || other == pid || (place == otherPlace) != samePlace {
				continue
			}
			if want == aliasDrops {
				// An apply can plan a kept row in a different process after
				// the same alias planned both it and its deposed copy.
				kept := fmt.Sprintf("%c-%s-%s", aliasKeeps, other, place)
				if _, err := fs.Stat(files, slashpath.Join(dir, kept)); err == nil {
					continue
				}
			}
			return want
		}
	}
	return 0
}

// A destroy can first refresh and plan keeps, then plan deletes in a separate
// process for each alias. In that case a sole refresh means there's only one row.
// Without refresh, the keeps and deletes come from the same walk.
func countAliasReads(peers []fs.DirEntry) int {
	reads := 0
	for _, peer := range peers {
		if strings.HasPrefix(peer.Name(), string(aliasReads)+"-") {
			reads++
		}
	}
	return reads
}

func (m *Meta) warnAliasDelete(ctx context.Context, row heldRow, report aliasPlan, ds *diag.Diagnostics) {
	var match aliasPlan
	if report == aliasKeeps {
		match = m.aliasPlan(ctx, row.uid, row.plannedID, report, aliasReplaces, aliasDrops)
	} else {
		// The delete of a deposed copy can see the keep from the plan process.
		// A takeover saved in this apply already protects the UID from deletion.
		if deletesReplaced(ctx) && m.takeovers.tookOver(row.uid, row.mark) {
			return
		}
		match = m.aliasPlan(ctx, row.uid, row.plannedID, report, aliasKeeps)
	}
	switch match {
	case 0:
	case aliasReplaces:
		ds.AddAttributeWarning(path.Root("id"), aliasReplacementSummary, aliasReplacementDetail(row))
	default:
		ds.AddAttributeWarning(path.Root("id"), "This plan deletes an object that two provider aliases hold",
			redactDiagnosticText(fmt.Sprintf("This plan deletes the %s %q with UID %q. An address under another provider alias holds the same object, so applying this plan deletes it for that address too. "+
				"If you want to keep the object, take only the unwanted address out of state with "+shellCommands("terraform state rm '<address>'")+", then plan again. If the plan already destroys both addresses, no action is needed.",
				ResourceName(row.kind), row.id, row.uid)))
	}
}

func (m *Meta) refuseAliasReplacement(ctx context.Context, row heldRow, ds *diag.Diagnostics) {
	if m.aliasPlan(ctx, row.uid, row.plannedID, aliasReplaces, aliasKeeps) != 0 {
		// Core discards warnings from the second plan of a replacement.
		ds.AddAttributeError(path.Root("id"), aliasReplacementSummary, aliasReplacementDetail(row)+"\n\n"+refusedDestroyAdvice)
	}
}

const aliasReplacementSummary = "A replacement can delete an object that two provider aliases hold"

func aliasReplacementDetail(row heldRow) string {
	return redactDiagnosticText(fmt.Sprintf("This plan replaces the %s %q with UID %q, which another provider alias also holds. The replacement can delete the object for both addresses. "+
		"To keep it, take only the address being replaced out of state with "+shellCommands("terraform state rm '<address>'")+", configure that address to create a separate object, and plan again.",
		ResourceName(row.kind), row.id, row.uid))
}

// Only a kept row establishes a conflict. A refresh by itself could be of the
// old row in a rename, and a replacement can have first planned to keep a row.
func (m *Meta) aliasKeepsObject(uid, kind, planProcess, resolving string, lateCreators ...string) bool {
	if m == nil || m.command == "" || uid == "" || kind == "" {
		return false
	}
	root, dir := m.aliasObject(uid, kind)
	if root == nil {
		return false
	}
	facts, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return false
	}
	self := strconv.Itoa(os.Getpid())
	for _, entry := range facts {
		if aliasKeepsFromPeer(root, dir, entry.Name(), self, planProcess, resolving, lateCreators...) {
			return true
		}
	}
	return false
}

func aliasKeepsFromPeer(root *os.Root, dir, name, self, planProcess, resolving string, lateCreators ...string) bool {
	fact, kept := strings.CutPrefix(name, string(aliasKeeps)+"-")
	pid, _, valid := strings.Cut(fact, "-")
	if !kept || !valid || pid == self || pid == planProcess || slices.Contains(lateCreators, pid) {
		return false
	}
	if resolving != "" {
		// Core can plan the same stopped row in both the plan and apply walks.
		if _, err := root.Stat(slashpath.Join(dir, fmt.Sprintf("%c-%s-%s", aliasResolving, pid, resolving))); err == nil {
			return false
		}
	}
	_, err := root.Stat(slashpath.Join(dir, string(aliasReplaces)+"-"+fact))
	return os.IsNotExist(err)
}
