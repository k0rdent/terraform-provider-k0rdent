//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// adviceReader does what a plan's text says, step by step and nothing else. The
// steps come from the text, so a text that leaves a step out or gives a wrong
// one loses the object or never gets to an empty plan.
type adviceReader struct {
	rename // The object that has to survive. It starts at address a.

	// renamed says that the user calls the edit a rename of a to b. to is the
	// address that gets the object, b if it isn't set.
	renamed bool
	to      string
	// both keeps the block at address a, for two addresses with one object.
	both bool
	// block is the resource at an address.
	block func(label, id, extra string) string
	// wantID is the ID in the configuration, if it isn't the object's.
	wantID string
	extra  string // Lines for the new address.
	beside string // Blocks that stay.
	// last replaces extra before the final destroy.
	last string

	moved, adopts, noAdopt, onlyOld bool
	// followed says that the last step was the advice of a refusal of two
	// addresses with one object, or the steps of the guide. The next plan mustn't
	// destroy address a, even if another warning of that plan would stop the reader.
	followed bool
}

var (
	adviceID    = regexp.MustCompile(`(?m)^\W*id\s+= "([^"]+)"`)
	adviceAdopt = regexp.MustCompile(`(?m)^\W*adopt_uid = "([^"]+)"`)
	adviceStart = regexp.MustCompile(`(?m)^\W*(Warning|Error): `)
	adviceGuide = regexp.MustCompile(`The section "([^"]+)" of the guide "([^"]+)" has the steps that keep`)
	guideStep   = regexp.MustCompile("(?m)^   ```shell\n((?:   .*\n)*?)   ```$")
)

// guideSteps is the text of a guide's section that has the steps for a plan that
// still destroys the object with a `moved` block.
func guideSteps(t *testing.T, section, guide string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "guides", "known-limitations.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), fmt.Sprintf("page_title: %q\n", guide)) {
		t.Fatalf("the text names the guide %q, which isn't the one with the steps", guide)
	}
	_, text, found := strings.Cut(string(raw), "\n## "+section+"\n")
	if !found {
		t.Fatalf("the guide %q has no section %q", guide, section)
	}
	text, _, _ = strings.Cut(text, "\n## ")
	_, text, found = strings.Cut(text, "\n### The plan still destroys the object with a `moved` block\n")
	if !found {
		t.Fatalf("the section %q has no steps for a plan that still destroys the object", section)
	}
	text, _, _ = strings.Cut(text, "\n### ")
	return text
}

// followGuide runs the commands of the guide's steps in their order. The last one
// has to be a plan, which the caller runs next and which mustn't destroy the
// object.
func (a *adviceReader) followGuide(t *testing.T, section, guide string) {
	t.Helper()
	addresses := strings.NewReplacer("<old address>", a.k.resource+".a", "<new address>", a.k.resource+"."+a.to)
	last := ""
	for _, step := range guideStep.FindAllStringSubmatch(guideSteps(t, section, guide), -1) {
		for line := range strings.Lines(step[1]) {
			last = strings.TrimSpace(line)
			switch command := strings.TrimPrefix(last, "terraform "); {
			case command == "plan":
			case strings.HasPrefix(command, "state rm '<") && strings.HasSuffix(command, ">'"):
				a.c.must("state", "rm", addresses.Replace(strings.Trim(strings.TrimPrefix(command, "state rm "), "'")))
			default:
				t.Fatalf("the guide has a command that this test doesn't know: %q", last)
			}
		}
	}
	if last != "terraform plan" {
		t.Fatalf("the guide's steps end with %q, want a plan", last)
	}
	a.followed = true
}

func (a *adviceReader) write() {
	id, extra := a.id, a.extra
	if a.wantID != "" {
		id = a.wantID
	}
	if a.noAdopt {
		extra = adviceAdopt.ReplaceAllString(extra, "")
	}
	if a.adopts {
		extra += fmt.Sprintf("  adopt_uid = %q\n", a.uid)
	}
	var blocks []string
	if a.both || a.onlyOld {
		blocks = append(blocks, a.block("a", a.id, ""))
	}
	if !a.onlyOld {
		blocks = append(blocks, a.block(a.to, id, extra))
	}
	if a.moved {
		blocks = append(blocks, fmt.Sprintf("moved {\n  from = %[1]s.a\n  to = %[1]s.%[2]s\n}\n", a.k.resource, a.to))
	}
	writeAliased(a.c, append(blocks, a.beside)...)
}

// leaves reports whether a plan destroys or replaces the object at address a.
func (a *adviceReader) leaves(plan string) bool {
	return regexp.MustCompile(regexp.QuoteMeta(a.k.resource) + `\.a (will be destroyed|must be replaced)`).MatchString(plan)
}

// step does the next step of the text and reports whether that was an edit, after
// which the text says to plan again.
func (a *adviceReader) step(t *testing.T, out string, refused bool) (edited bool) {
	t.Helper()
	said := ""
	if at := adviceStart.FindStringIndex(out); at != nil {
		said = out[at[0]:]
	}
	flat := strings.Join(strings.Fields(strings.ReplaceAll(said, "│", " ")), " ")
	says := func(text string) bool { return strings.Contains(strings.ToLower(flat), strings.ToLower(text)) }

	id := adviceID.FindStringSubmatch(said)
	if id != nil && a.wantID != "" && says("first put its `id` in the resource") {
		a.wantID = ""
		return true
	}
	if a.both && refused {
		a.both, a.followed = false, true
		switch {
		case a.renamed && says("add a `moved` block") || a.renamed && says("use a `moved` block"):
			a.moved, a.noAdopt = true, says("remove the old block and `adopt_uid`") || says("and remove `adopt_uid`")
		case says("leave that one as it is") || says("keep that one, because") || says("keep the address that already holds it"):
			a.onlyOld = true
		}
		return true
	}
	if a.leaves(out) {
		if says("add a `moved` block") && !a.moved && (a.renamed || !says("if you renamed")) {
			a.moved = true
			return true
		}
		if says("terraform state rm '<") {
			a.c.must("state", "rm", a.k.resource+".a")
			return true
		}
		if a.moved {
			// The text has no step left of its own, so it has to name the guide.
			named := adviceGuide.FindStringSubmatch(flat)
			if named == nil || !says("if the next plan still destroys or replaces") {
				t.Fatalf("the plan still destroys the object, and its text names no steps:\n%s", out)
			}
			a.followGuide(t, named[1], named[2])
			return true
		}
	}
	if adopt := adviceAdopt.FindStringSubmatch(said); adopt != nil && !a.adopts && !a.noAdopt {
		if id != nil {
			a.wantID = ""
		}
		a.adopts = adopt[1] == a.uid
	}
	return false
}

// deleted reports whether sent has a delete of this object, whatever its answer.
// The ID of another object can start with this one's.
func (a *adviceReader) deleted(sent []string) bool {
	return slices.ContainsFunc(sent, func(w string) bool {
		return w == a.deletes() || strings.HasPrefix(w, a.deletes()+" answered ")
	})
}

// follow plans, does what the text says, and applies once the text asks for
// nothing else. The object has to stay the same one, without a delete, the plan
// after that has to be empty, and a destroy has to work.
func (a *adviceReader) follow(t *testing.T) {
	t.Helper()
	if a.to == "" {
		a.to = "b"
	}
	a.order.take()
	var sent []string
	for step := 0; ; step++ {
		a.write()
		out, code := a.c.runCode("plan")
		if a.followed && a.leaves(out) {
			t.Fatalf("the plan after the advice still destroys the object:\n%s", out)
		}
		a.followed = false
		if code == 0 && strings.Contains(out, "No changes.") {
			break
		}
		if step == 7 {
			t.Fatalf("the advice doesn't lead to an empty plan:\n%s", out)
		}
		if a.step(t, out, code != 0) {
			continue
		}
		a.write()
		out, code = a.c.runCode("apply", "-auto-approve")
		sent = append(sent, a.order.take()...)
		if a.deleted(sent) {
			t.Fatalf("following the advice deleted the object, sent %q:\n%s", sent, out)
		}
		if code != 0 && !a.step(t, out, true) {
			t.Fatalf("the apply failed after the advice was followed:\n%s", out)
		}
	}
	if a.k.resource != webhookType && fakeUID(t, a.object()) != a.uid {
		t.Fatalf("the object isn't the one from before: %s, want %s", fakeUID(t, a.object()), a.uid)
	}
	if len(a.c.rowsAt(a.k.resource+".a"))+len(a.c.rowsAt(a.k.resource+"."+a.to)) != 1 {
		t.Fatalf("state holds %+v, want the object at one address", a.c.heldRows())
	}
	if a.last != "" {
		a.extra = a.last
		a.write()
	}
	a.c.must("destroy", "-auto-approve")
	if sent := a.order.take(); !a.deleted(sent) {
		t.Errorf("the destroy sent %q, want a delete of the object", sent)
	}
	if status, _, err := readFake(a.object()); a.k.resource != webhookType && (err != nil || status != http.StatusNotFound) {
		t.Errorf("the object is still there after the destroy: %d %v", status, err)
	}
}

// startAdvice applies the object at address a, with beside.
func startAdvice(t *testing.T, a adviceReader) *adviceReader {
	t.Helper()
	fakeOnly(t, "it follows advice that could delete an object")
	t.Parallel()
	a.c = newCLIRun(t)
	a.order = orderInFrontOf(t, a.c, a.object())
	a.c.destroyOnCleanup()
	writeAliased(a.c, a.block("a", a.id, ""), a.beside)
	a.c.must("apply", "-auto-approve")
	if a.k.resource != webhookType {
		a.uid = fakeUID(t, a.object())
	}
	return &a
}

var adviceToken = regexp.MustCompile(`(?m)^\s*create_token = .*\n`)

// kindBlock is a block of an adopting kind, with or without its token.
func kindBlock(k adoptingKind, token bool) func(label, id, extra string) string {
	return func(label, id, extra string) string {
		block := k.block(label, id, extra)
		if !token {
			block = adviceToken.ReplaceAllString(block, "")
		}
		return block
	}
}

// TestAccAdvice_Rename covers every kind that `adopt_uid` can take over, without
// a token. A user who doesn't call it a rename gets there too.
func TestAccAdvice_Rename(t *testing.T) {
	t.Parallel()
	kinds := append(generatedCreateCasesUnder("acc-advice-parent"),
		generatedCreateCase{name: "instance-group", resource: instanceGroupType, collection: generatedProjectPath + accProject + "/compute/instance-groups"},
		generatedCreateCase{name: "cluster", resource: clusterType, collection: clusterCollection, fields: adoptingKinds()[2].fields})
	for _, tc := range kinds {
		for _, renamed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/renamed=%t", tc.name, renamed), func(t *testing.T) {
				tc := tc // The two runs are parallel, and each changes it.
				suffix := fmt.Sprintf("-%t", renamed)
				for _, own := range generatedCreateCasesUnder("acc-advice" + suffix) {
					if own.name == tc.name {
						tc = own // Each run needs its own parent.
					}
				}
				block := func(label, id, extra string) string {
					if tc.resource == instanceGroupType {
						return strings.Replace(instanceGroupConfig(id, 1), `"test" {`, fmt.Sprintf("%q {\n%s", label, extra), 1)
					}
					return fmt.Sprintf("resource %q %q {\n  id = %q\n%s%s}\n", tc.resource, label, id, extra, tc.fields)
				}
				a := startAdvice(t, adviceReader{renamed: renamed, block: block, beside: tc.parent, rename: rename{
					k: adoptingKind{resource: tc.resource, collection: tc.collection}, id: "acc-advice-" + tc.name + suffix}})
				a.follow(t)
			})
		}
	}
	for _, renamed := range []bool{true, false} {
		t.Run(fmt.Sprintf("vpc-peering-new-id/renamed=%t", renamed), func(t *testing.T) {
			for _, tc := range generatedCreateCasesUnder(fmt.Sprintf("acc-advice-dir-%t", renamed)) {
				if tc.resource != peeringType {
					continue
				}
				a := startAdvice(t, adviceReader{renamed: renamed, beside: tc.parent, wantID: "acc-advice-other",
					block: func(label, id, extra string) string {
						return fmt.Sprintf("resource %q %q {\n  id = %q\n%s%s}\n", tc.resource, label, id, extra, tc.fields)
					},
					rename: rename{k: adoptingKind{resource: tc.resource, collection: tc.collection}, id: "acc-advice-dir"}})
				a.follow(t)
			}
		})
	}
}

// TestAccAdvice_TokenRename covers a rename that the token can take over, also
// to another provider alias, where only the plan's text can stop the delete.
func TestAccAdvice_TokenRename(t *testing.T) {
	t.Parallel()
	for _, k := range adoptingKinds() {
		for _, renamed := range []bool{true, false} {
			for name, extra := range map[string]string{"same": "", "alias": inAlias} {
				t.Run(fmt.Sprintf("%s/%s/renamed=%t", k.name, name, renamed), func(t *testing.T) {
					a := startAdvice(t, adviceReader{renamed: renamed, extra: extra, block: kindBlock(k, true),
						rename: rename{k: k, id: fmt.Sprintf("acc-advice-tok-%s-%s-%t", k.name, name, renamed)}})
					a.follow(t)
				})
			}
		}
	}
}

// TestAccAdvice_Shift covers an address that has another object and now gets the
// ID of this one, whose own address goes. A `moved` block can't help there.
func TestAccAdvice_Shift(t *testing.T) {
	t.Parallel()
	for _, k := range adoptingKinds() {
		for _, token := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/token=%t", k.name, token), func(t *testing.T) {
				id := fmt.Sprintf("acc-advice-shift-%s-%t", k.name, token)
				block := kindBlock(k, token)
				a := startAdvice(t, adviceReader{to: "first", block: block, beside: block("first", id+"-1", ""), rename: rename{k: k, id: id}})
				a.beside = ""
				a.follow(t)
			})
		}
	}
}

// TestAccAdvice_TwoAddresses covers a second address with the ID of an object
// that the state holds.
func TestAccAdvice_TwoAddresses(t *testing.T) {
	t.Parallel()
	for _, k := range adoptingKinds() {
		for _, token := range []bool{true, false} {
			for _, renamed := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/token=%t/renamed=%t", k.name, token, renamed), func(t *testing.T) {
					a := startAdvice(t, adviceReader{renamed: renamed, both: true, block: kindBlock(k, token),
						rename: rename{k: k, id: fmt.Sprintf("acc-advice-two-%s-%t-%t", k.name, token, renamed)}})
					a.follow(t)
				})
			}
		}
	}
}

func TestAccAdvice_Webhook(t *testing.T) {
	t.Parallel()
	for _, way := range []string{"held", "held-renamed", "two-adopt", "renamed", "gone"} {
		t.Run(way, func(t *testing.T) {
			hook := "acc-advice-" + way
			a := startAdvice(t, adviceReader{
				renamed: strings.HasSuffix(way, "renamed"), both: strings.HasPrefix(way, "held"),
				block:  func(label, _, extra string) string { return webhookAdoptions(hook, extra, label) },
				rename: rename{k: adoptingKind{resource: webhookType, collection: generatedWebhooks}},
			})
			a.id = a.c.cliInstance(webhookType + ".a").Attributes.ID
			a.uid = a.id
			a.order.object = a.object()
			a.extra = fmt.Sprintf("  adopt_uid = %q\n", a.id)
			if way == "two-adopt" {
				a.c.must("state", "rm", webhookType+".a")
				writeAliased(a.c, webhookAdoptions(hook, a.extra, "a", "b"))
				out, code := a.c.runCode("apply", "-auto-approve")
				if code == 0 {
					t.Fatalf("both addresses took the subscription over:\n%s", out)
				}
				// Address a has to be the one that has it.
				if len(a.c.rowsAt(webhookType+".b")) != 0 {
					a.c.must("state", "mv", webhookType+".b", webhookType+".a")
				}
				a.both = true
				a.step(t, out, true)
			}
			a.follow(t)
		})
	}
}

// TestAccAdvice_AfterAStoppedRename has an apply that left an entry without an
// object at the new address. Terraform then ignores a `moved` block.
func TestAccAdvice_AfterAStoppedRename(t *testing.T) {
	t.Parallel()
	for i, k := range adoptingKinds() {
		if k.name == "security-group" {
			continue // Its plan refuses every value that the apply could.
		}
		for _, way := range []string{"token", "adopt-only"} {
			if way == "adopt-only" && k.name != "cluster" {
				continue
			}
			t.Run(k.name+"/"+way, func(t *testing.T) {
				last := func(count int, dep string) string {
					return fmt.Sprintf("resource \"terraform_data\" \"last\" {\n  count = %d\n%s  provisioner \"local-exec\" {\n    when = destroy\n    command = \"test -e ok\"\n  }\n}\n", count, dep)
				}
				value := func(v string) string {
					return fmt.Sprintf("resource \"terraform_data\" \"v\" {\n  input = %q\n}\n", v)
				}
				a := startAdvice(t, adviceReader{renamed: true, block: kindBlock(k, true), beside: last(1, "  depends_on = ["+k.resource+".a]\n"),
					rename: rename{k: k, id: "acc-advice-stop-" + k.name + "-" + way}})
				bad, wrong := strings.Replace(k.block("b", a.id, ""), `vlan_id = "auto"`, "vlan_id = terraform_data.v.output", 1), "99999"
				if i == 2 {
					bad, wrong = strings.Replace(k.block("b", a.id, ""), "node_count = 2", "node_count = tonumber(terraform_data.v.output)", 1), "-5"
				}
				writeAliased(a.c, bad, last(0, ""), value(wrong))
				if out, code := a.c.runCode("apply", "-auto-approve"); code == 0 {
					t.Fatalf("the apply with a wrong value passed:\n%s", out)
				}
				if raw, _ := a.c.runCode("state", "pull"); !strings.Contains(strings.ReplaceAll(raw, " ", ""), `"name":"b"`) {
					t.Fatalf("the state has no entry for the new address:\n%s", raw)
				}
				writeFile(t, a.c.dir+"/ok", "")
				a.beside = last(0, "") + value("1")
				if way == "adopt-only" {
					a.extra, a.last = "  adopt_only = true\n", "  adopt_only = false\n"
				}
				a.follow(t)
			})
		}
	}
}
