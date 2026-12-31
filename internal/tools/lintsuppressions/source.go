package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"iter"
	"path"
	"regexp"
	"slices"
	"strings"
)

type sourceEvidence struct {
	nolint []string
	gosec  []gosecDirective
}

func inspectSource(tree fs.FS, paths []string) (sourceEvidence, error) {
	var evidence sourceEvidence
	for _, name := range paths {
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		raw, set, file, err := parseSource(tree, name)
		if err != nil {
			return sourceEvidence{}, err
		}
		evidence.inspectSuppressions(set, file)
		if gosecMarker.Match(raw) {
			evidence.inspectGosec(set, file, name)
		}
	}
	return evidence, nil
}

func parseSource(tree fs.FS, name string) ([]byte, *token.FileSet, *ast.File, error) {
	raw, err := fs.ReadFile(tree, name)
	if err != nil {
		return nil, nil, nil, err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, raw, parser.ParseComments)
	return raw, set, file, err
}

func sourceComments(groups []*ast.CommentGroup) iter.Seq[*ast.Comment] {
	return func(yield func(*ast.Comment) bool) {
		for _, group := range groups {
			for _, comment := range group.List {
				if !yield(comment) {
					return
				}
			}
		}
	}
}

func (e *sourceEvidence) inspectSuppressions(set *token.FileSet, file *ast.File) {
	for comment := range sourceComments(file.Comments) {
		isSuppression, reason := suppressionReason(comment.Text)
		if !isSuppression {
			continue
		}
		if reason == "" {
			e.nolint = append(e.nolint, sourceLine(set, comment.Pos()))
		}
	}
}

var nolintDirective = regexp.MustCompile(`^nolint(?:[: \t]|$)`)

func suppressionReason(text string) (bool, string) {
	text, line := strings.CutPrefix(text, "//")
	body := strings.TrimSpace(text)
	if !line || !nolintDirective.MatchString(body) {
		return false, ""
	}
	_, reason, _ := strings.Cut(body, "//")
	return true, strings.TrimSpace(reason)
}

type gosecSite struct {
	dir, statement string
}

type gosecApproval struct {
	gosecSite
	rules string
}

type gosecDirective struct {
	site        gosecSite
	line, rules string
}

const (
	realAPIDir        = "internal/realapi"
	sdkDir            = "internal/k0rdent"
	benchDir          = "internal/tools/bench"
	commentRatchetDir = "internal/tools/commentratchet"
	demoDir           = "internal/tools/demo"
	doctorDir         = "internal/tools/doctor"
	goldenCommitsDir  = "internal/tools/goldencommits"
	measureDir        = "internal/tools/measure"
	providerLinesDir  = "internal/tools/providerlines"
	publicTextDir     = "internal/tools/publictext"
	releaseDir        = "internal/tools/release"
	signingKeyDir     = "internal/tools/release/signingkey"
	repoAuditDir      = "internal/tools/repoaudit"
	commandRules      = "G204 G702"
)

// Pin native gosec exceptions to exact statements and declarations.
var gosecBudget = map[gosecApproval]int{
	{gosecSite{"internal/poolcapacity", `cmd := exec.CommandContext(ctx, "kubectl", "--context="+kube, "get", "--raw=/apis/"+machineAPI+"/machines")`}, "G204"}:                                                                     1,
	{gosecSite{"internal/fakeserver", "cmd := exec.CommandContext(context.Background(), \"go\", args...)"}, "G204"}:                                                                                                                 1,
	{gosecSite{"internal/fakeserver", "cmd := exec.CommandContext(context.Background(), o.Bin.path, o.args()...)"}, "G204"}:                                                                                                         1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(ctx, drift.path, args...)"}, "G204"}:                                                                                                                                         1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(context.Background(), bin.path, config.args()...)"}, "G204"}:                                                                                                                 1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(context.Background(), bin.path, \"record\", \"-upstream\", upstream, \"-out\", capture)"}, "G204"}:                                                                           1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(ctx, \"kubectl\", \"--context=\"+kubeContext, \"get\", \"--raw=/api/v1/events\")"}, "G204"}:                                                                                  1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(ctx, \"kubectl\", args...)"}, "G204"}:                                                                                                                                        1,
	{gosecSite{realAPIDir, "cmd := exec.Command(l.bin.Path(), args...)"}, "G204"}:                                                                                                                                                   1,
	{gosecSite{realAPIDir, "return recordGitOutput(dir, exec.Command(\"git\", append([]string{\"hash-object\", \"--\"}, files...)...))"}, "G204"}:                                                                                   1,
	{gosecSite{realAPIDir, "return recordGitOutput(dir, exec.Command(\"git\", append([]string{\"ls-files\", \"--cached\", \"--others\", \"--exclude-standard\", \"--\"}, specs...)...))"}, "G204"}:                                  1,
	{gosecSite{realAPIDir, "return recordGitOutput(dir, exec.Command(\"git\", append([]string{\"ls-files\", \"--cached\", \"--others\", \"--exclude-standard\", \"-z\", \"--\"}, specs...)...))"}, "G204"}:                          1,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(ctx, \"kubectl\", \"--context=\"+kubeContext, \"get\", \"deploy\", \"--all-namespaces\", \"-o\", imageJSONPath)"}, commandRules}:                                             1,
	{gosecSite{realAPIDir, "cmd := exec.Command(s.bin.Path(), args...)"}, "G204"}:                                                                                                                                                   1,
	{gosecSite{realAPIDir, "cmd := exec.Command(r.bin.Path(), args...)"}, "G204"}:                                                                                                                                                   2,
	{gosecSite{realAPIDir, "cmd := exec.CommandContext(ctx, \"go\", args...)"}, "G204"}:                                                                                                                                             2,
	{gosecSite{realAPIDir, "out, err := exec.Command(bin.Path(), \"version\").Output()"}, "G204"}:                                                                                                                                   1,
	{gosecSite{benchDir, "cmd := exec.Command(\"go\", args...)"}, "G204"}:                                                                                                                                                           1,
	{gosecSite{benchDir, "v, err := exec.Command(tf.Path(), \"version\", \"-json\").Output()"}, "G204"}:                                                                                                                             1,
	{gosecSite{benchDir, "f.cmd = exec.Command(bin.path, \"-secrets-file\", secrets, \"-latency\", latency.String())"}, "G204"}:                                                                                                     1,
	{gosecSite{benchDir, "cmd := exec.Command(tf.Path(), args...)"}, "G204"}:                                                                                                                                                        1,
	{gosecSite{benchDir, "cmd := exec.Command(\"ps\", \"-o\", \"time=\", \"-p\", strconv.Itoa(pid))"}, "G204"}:                                                                                                                      1,
	{gosecSite{commentRatchetDir, "raw, err := gitOut(dir, nil, exec.Command(\"git\", \"cat-file\", \"blob\", \"--\", mergeBase+\":\"+filepath.ToSlash(rel)))"}, "G204"}:                                                            1,
	{gosecSite{commentRatchetDir, "raw, err := gitOut(dir, nil, exec.Command(\"git\", \"merge-base\", \"--\", \"HEAD\", base))"}, "G204"}:                                                                                           1,
	{gosecSite{commentRatchetDir, "out, err := gitOut(dir, env, exec.Command(\"git\", \"diff\", \"--cached\", \"--no-ext-diff\", \"-M\", \"--name-status\", \"--diff-filter=R\", \"-z\", mergeBase, \"--\", goPathspec))"}, "G204"}: 1,
	{gosecSite{demoDir, "cmd := exec.CommandContext(context.Background(), \"go\", args...)"}, "G204"}:                                                                                                                               1,
	{gosecSite{demoDir, "d.note(fmt.Sprintf(\"runner: %s,  %s\", version(exec.Command(d.tfBin.Path(), \"version\")), goVersion[min(2, len(goVersion)-1)]))"}, "G204"}:                                                               1,
	{gosecSite{demoDir, "cmd := exec.Command(d.tfBin.Path(), args...)"}, "G204"}:                                                                                                                                                    1,
	{gosecSite{doctorDir, "out := d.output(exec.Command(executable, \"version\"))"}, "G204"}:                                                                                                                                        2,
	{gosecSite{doctorDir, "v := d.output(exec.Command(executable, \"--version\"))"}, "G204"}:                                                                                                                                        1,
	{gosecSite{doctorDir, "v := strings.TrimPrefix(strings.TrimSpace(d.output(exec.Command(executable, \"env\", \"GOVERSION\"))), \"go\")"}, "G204"}:                                                                                1,
	{gosecSite{doctorDir, "if _, running := quiet.Run(d.env, d.repo, exec.Command(executable, \"version\", \"--format\", \"{{.Server.Version}}\")); !running {\n\td.warn(\"docker is installed but the daemon is not running\")\n\td.hint(hints[\"daemon\"])\n\td.tier2++\n} else {\n\td.good(\"docker daemon is running\")\n\tout := d.output(exec.Command(d.lookPath(toolDocker), \"info\", \"--format\", \"{{.NCPU}}\"))\n\tcpus, err := strconv.Atoi(strings.TrimSpace(out))\n\tswitch {\n\tcase err != nil:\n\t\td.warn(\"could not read the docker CPU count\")\n\tcase cpus >= kindMinCPU:\n\t\td.good(fmt.Sprintf(\"docker has %d CPUs\", cpus))\n\tdefault:\n\t\td.warn(fmt.Sprintf(\"docker has only %d CPUs; the kind stack needs about %d\", cpus, kindMinCPU))\n\t\td.note(\"with fewer, pods stay Pending on 'Insufficient cpu' and 'make real-api-stack' times out\")\n\t\td.hint(hints[\"cpus\"])\n\t\td.tier2++\n\t}\n}"}, "G204"}: 1,
	{gosecSite{doctorDir, "out := d.output(exec.Command(d.lookPath(toolDocker), \"info\", \"--format\", \"{{.NCPU}}\"))"}, "G204"}:                                                                                                                         1,
	{gosecSite{"internal/tools/docsections", "cmd := exec.CommandContext(ctx, binary, append([]string{\"generate\", \"--provider-dir\", work}, args...)...)"}, "G204"}:                                                                                     1,
	{gosecSite{goldenCommitsDir, "line, err := gitOutput(dir, exec.Command(\"git\", \"rev-list\", \"--parents\", \"-n\", \"1\", commit, \"--\"))"}, commandRules}:                                                                                          1,
	{gosecSite{goldenCommitsDir, "list, err := gitOutput(dir, exec.Command(\"git\", \"rev-list\", \"--end-of-options\", revisions, \"--\"))"}, commandRules}:                                                                                               1,
	{gosecSite{goldenCommitsDir, "files, err := gitOutput(dir, exec.Command(\"git\", append(args, \"--\")...))"}, "G204"}:                                                                                                                                  1,
	{gosecSite{goldenCommitsDir, "merged, mergeErr := gitOutput(dir, exec.Command(\"git\", \"merge-tree\", \"--write-tree\", \"--no-messages\", \"--\", parents[0], parents[1]))"}, "G204"}:                                                                1,
	{gosecSite{goldenCommitsDir, "subject, err := gitOutput(dir, exec.Command(\"git\", \"log\", \"-1\", \"--format=%s\", \"--end-of-options\", commit, \"--\"))"}, commandRules}:                                                                           1,
	{gosecSite{measureDir, "return configureGo(exec.Command(\"go\", args...), dir, version), nil"}, "G204"}:                                                                                                                                                1,
	{gosecSite{measureDir, "matches, err := gitOutput(dir, exec.Command(\"git\", \"ls-files\", \"-z\", \"--cached\", \"--\", \":(top,glob)\"+rule.pattern))"}, "G204"}:                                                                                     1,
	{gosecSite{measureDir, "raw, err := runScanner(tree, m.goVersion, exec.Command(binary.path, \"-db\", m.vulnDB, \"-mode=binary\", \"-json\", provider))"}, "G204"}:                                                                                      1,
	{gosecSite{measureDir, "cmd = configureGo(exec.Command(\"go\", \"install\", \"-trimpath\", pkg), tree, version)"}, "G204"}:                                                                                                                             1,
	{gosecSite{measureDir, "raw, err := runScanner(tree, version, exec.Command(binary.path, args...), 1)"}, "G204"}:                                                                                                                                        1,
	{gosecSite{providerLinesDir, "data, err := gitBytes(dir, exec.CommandContext(ctx, \"git\", \"archive\", id))"}, "G204"}:                                                                                                                                1,
	{gosecSite{providerLinesDir, "common, err := gitBytes(dir, exec.CommandContext(ctx, \"git\", \"merge-base\", \"--\", \"HEAD\", id))"}, "G204"}:                                                                                                         1,
	{gosecSite{providerLinesDir, "ref, err := gitBytes(dir, exec.CommandContext(ctx, \"git\", \"rev-parse\", \"--verify\", \"--end-of-options\", baseRef+\"^{commit}\"))"}, "G204"}:                                                                        1,
	{gosecSite{providerLinesDir, "diff, err := gitBytes(dir, exec.CommandContext(ctx, \"git\", \"diff\", \"--name-only\", \"-z\", \"--no-renames\", \"--no-ext-diff\", base, \"--\", goldenDir))"}, "G204"}:                                                1,
	{gosecSite{publicTextDir, "log, err := gitOutput(exec.Command(\"git\", \"log\", \"-z\", \"--format=%H%n%an <%ae>%n%cn <%ce>%n%B\", \"--end-of-options\", revisions, \"--\"))"}, commandRules}:                                                          1,
	{gosecSite{publicTextDir, "return gitOutput(exec.Command(\"git\", \"cat-file\", \"blob\", \"--\", \":\"+path))"}, "G204"}:                                                                                                                              1,
	{gosecSite{publicTextDir, "out, err := gitOutput(exec.Command(\"git\", append([]string{\"ls-files\", \"-z\", \"--\"}, args...)...))"}, commandRules}:                                                                                                   1,
	{gosecSite{releaseDir, "cmd := exec.Command(\"make\", argv...)"}, "G204"}:                                                                                                                                                                              1,
	{gosecSite{releaseDir, "build := exec.CommandContext(ctx, \"go\", buildArgs...)"}, "G204"}:                                                                                                                                                             1,
	{gosecSite{releaseDir, "cmd := exec.Command(\"go\", \"run\", \"./internal/tools/release\", kindPartCommand, part.CLI, part.Step)"}, "G204"}:                                                                                                            1,
	{gosecSite{releaseDir, "cmd := exec.CommandContext(ctx, \"git\", args...)"}, "G204"}:                                                                                                                                                                   1,
	{gosecSite{releaseDir, "return syscall.Exec(resolved, append([]string{path}, args...), environment)"}, "G204"}:                                                                                                                                         1,
	{gosecSite{releaseDir, "run := exec.CommandContext(context.Background(), binary, runArgs...)"}, "G204"}:                                                                                                                                                1,
	{gosecSite{releaseDir, "ignored, ignoreErr := hardwareGit(exec.Command(\"git\", \"check-ignore\", \"--\", ignorePath))"}, "G204"}:                                                                                                                      1,
	{gosecSite{releaseDir, "tracked, err := hardwareGit(exec.Command(\"git\", \"ls-files\", \"--\", \":(literal)\"+filepath.ToSlash(relative)))"}, "G204"}:                                                                                                 1,
	{gosecSite{releaseDir, "diff, err := proofGit(dir, exec.Command(\"git\", noReplacementObjects, \"diff-tree\", \"--no-commit-id\", \"--no-renames\", \"--no-ext-diff\", \"-r\", \"--raw\", \"-z\", gitRevisionBoundary, tag, proof, \"--\"))"}, "G204"}: 1,
	{gosecSite{releaseDir, "return proofGit(dir, exec.Command(\"git\", noReplacementObjects, \"cat-file\", kind, \"--\", object))"}, "G204"}:                                                                                                               1,
	{gosecSite{releaseDir, "parents, err := proofGit(dir, exec.Command(\"git\", noReplacementObjects, \"rev-list\", \"--parents\", \"-n\", \"1\", gitRevisionBoundary, proof, \"--\"))"}, "G204"}:                                                          1,
	{gosecSite{releaseDir, "refs, err := proofGit(dir, exec.Command(\"git\", noReplacementObjects, \"for-each-ref\", \"--contains=\"+proof, \"--format=%(refname)\", \"refs/remotes/origin/\"))"}, "G204"}:                                                 1,
	{gosecSite{releaseDir, "raw, err := proofGit(dir, exec.Command(\"git\", noReplacementObjects, \"rev-parse\", \"--verify\", gitRevisionBoundary, commit+\"^{tree}\"))"}, "G204"}:                                                                        1,
	{gosecSite{releaseDir, "cmd := exec.Command(path, \"log\", \"-z\", \"--no-show-signature\", \"--format=%H%x00%an%x00%s\", \"--end-of-options\", commitRange, \"--\")"}, "G204"}:                                                                        1,
	{gosecSite{signingKeyDir, "secretListing, err := c.gpg(\"\", exec.Command(\"gpg\", gpgBatchFlag, \"--with-colons\", \"--fixed-list-mode\", \"--list-secret-keys\", \"--\", asSet))"}, "G204"}:                                                          1,
	{gosecSite{signingKeyDir, "listing, err := c.gpg(\"\", exec.Command(\"gpg\", gpgBatchFlag, \"--with-colons\", \"--fixed-list-mode\", \"--show-keys\", \"--\", c.keyfile))"}, "G204"}:                                                                   1,
	{gosecSite{signingKeyDir, "quiet.Run(nil, \"\", exec.Command(\"gpgconf\", gpgHomeDirFlag, verifier, \"--kill\", \"all\"))"}, "G204"}:                                                                                                                   1,
	{gosecSite{signingKeyDir, "if _, err := c.gpg(\"\", exec.Command(\"gpg\", gpgBatchFlag, \"--yes\", \"--pinentry-mode\", \"loopback\", \"--passphrase-file\", c.env[\"GPG_PASSPHRASE_FILE\"], \"--local-user\", asSet, \"--output\", sig, \"--detach-sign\", \"--\", probe)); err != nil {\n\treturn \"\", \"\", fmt.Errorf(\"gpg couldn't sign with %s: %w\", fpr, err)\n}"}, "G204"}: 1,
	{gosecSite{signingKeyDir, "if _, err := c.gpg(\"\", exec.Command(\"gpg\", gpgBatchFlag, gpgHomeDirFlag, verifier, \"--import\", \"--\", c.keyfile)); err != nil {\n\tc.error(\"Unreadable signing key\", \"gpg couldn't import \"+c.keyfile+\" to verify against it.\")\n\treturn\n}"}, "G204"}:                                                                                       1,
	{gosecSite{signingKeyDir, "localStatus, _ := quiet.Run(c.env.List(), \"\", exec.Command(\"gpg\", gpgBatchFlag, \"--status-fd=1\", \"--verify\", \"--\", sig, probe))"}, "G204"}:                                                                                                                                                                                                       1,
	{gosecSite{signingKeyDir, "status, _ := quiet.Run(c.env.List(), \"\", exec.Command(\"gpg\", gpgBatchFlag, gpgHomeDirFlag, verifier, \"--status-fd=1\", \"--verify\", \"--\", sig, probe))"}, "G204"}:                                                                                                                                                                                  1,
	{gosecSite{releaseDir, "return v.runGit(exec.Command(\"git\", \"-c\", ignoreAmbiguousRefs, \"rev-list\", \"--first-parent\", hash, \"--\"))"}, "G204"}:                                                                                                                                                                                                                                1,
	{gosecSite{releaseDir, "if _, err := v.runGit(exec.Command(\"git\", \"-c\", warnAmbiguousRefs, \"show-ref\", \"--verify\", \"--quiet\", \"--\", ref)); err != nil {\n\treturn \"\", err\n}"}, "G204"}:                                                                                                                                                                                 1,
	{gosecSite{releaseDir, "history, err := v.runGit(exec.Command(\"git\", \"-c\", warnAmbiguousRefs, \"rev-list\", \"--first-parent\", \"--end-of-options\", ref, \"--\"))"}, "G204"}:                                                                                                                                                                                                    1,
	{gosecSite{releaseDir, "_, err := v.runGit(exec.Command(\"git\", \"-c\", ignoreAmbiguousRefs, \"merge-base\", \"--is-ancestor\", \"--\", commit, head))"}, "G204"}:                                                                                                                                                                                                                    1,
	{gosecSite{releaseDir, "id, err := v.runGit(exec.Command(\"git\", \"-c\", warnAmbiguousRefs, \"rev-parse\", \"--verify\", \"--quiet\", \"--end-of-options\", tagRefPrefix+tag+peel))"}, "G204"}:                                                                                                                                                                                       1,
	{gosecSite{repoAuditDir, "cmd := exec.Command(binary.path, args...)"}, "G204"}:                                                                                                                                                1,
	{gosecSite{repoAuditDir, "build := exec.CommandContext(context.Background(), \"go\", buildArgs...)"}, "G204"}:                                                                                                                 1,
	{gosecSite{repoAuditDir, "return quiet.Command(nil, a.root, exec.Command(binary, \"diff\", \"--check\", \"--quiet\", \"--verbose\", \"--uncoloured\", \"--fmtcompat\", \"--pattern\", \"*.go\", \".\")), nil"}, commandRules}: 1,
	{gosecSite{repoAuditDir, "return quiet.Command(nil, a.root, exec.Command(binary, \"-json\", \"./...\")), nil"}, commandRules}:                                                                                                 1,
	{gosecSite{repoAuditDir, "return quiet.Command(env, dir, exec.Command(binary, \"--recursive\", \"--format=json\", \"--config=\"+config)), nil"}, commandRules}:                                                                1,
	{gosecSite{repoAuditDir, "cmd := exec.Command(\"git\", \"rev-parse\", \"--verify\", \"--end-of-options\", revision+\"^{commit}\")"}, commandRules}:                                                                            1,
	{gosecSite{repoAuditDir, "copyIndex := exec.Command(\"git\", \"checkout-index\", \"--all\", \"--prefix=\"+tree+string(os.PathSeparator))"}, "G204"}:                                                                           1,
	{gosecSite{repoAuditDir, "code, err := a.runAudit(exec.CommandContext(context.Background(), binary.path, flags...))"}, commandRules}:                                                                                          1,
	{gosecSite{repoAuditDir, "return a.runAudit(exec.CommandContext(context.Background(), binary.path, flags...))"}, "G204"}:                                                                                                      1,
	{gosecSite{repoAuditDir, "return exec.Command(binary.path, \"scan\", \"source\", \"--recursive\", \"--x-plugins=github/actions\", \"--all-packages\", \"--format=json\", \".\")"}, "G204"}:                                    1,
	{gosecSite{repoAuditDir, "return exec.Command(binary.path, \"scan\", \"source\", \"--recursive\", \"--x-plugins=github/actions\", \".\")"}, "G204"}:                                                                           1,
	{gosecSite{sdkDir, "const ListServiceAccountCredentialsPathOrgIdPattern = `^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`"}, "G101"}:                                                                                                      1,
	{gosecSite{sdkDir, "const ServiceAccountCredentialIdPattern = `^cred[-_][0-9a-f]{32}$`"}, "G101"}:                                                                                                                             1,
	{gosecSite{sdkDir, "const SshUserSshPublicKeyCredentialsItemPattern = `^/v1/regions/[^/]+/projects/[^/]+/credentials/mcred-[0-9A-TV-Za-tv-z]{26}$`"}, "G101"}:                                                                 1,
	{gosecSite{"internal/k0rdent/sdk/recovery", "const CreateTokenTag = \"terraform-provider-k0rdent/create-token\""}, "G101"}:                                                                                                    1,
}

var gosecMarker = regexp.MustCompile(`#nosec|gosec:disable`)

var gosecComment = regexp.MustCompile(`^//[ \t]*#nosec[ \t]+(G[0-9]{3}(?:[ \t]+G[0-9]{3})*)[ \t]+--[ \t]+\S.*$`)

func (e *sourceEvidence) inspectGosec(set *token.FileSet, file *ast.File, name string) {
	for target, groups := range ast.NewCommentMap(set, file, file.Comments) {
		for comment := range sourceComments(groups) {
			text := comment.Text
			if gosecMarker.MatchString(text) {
				line := fmt.Sprintf("%s:%d", name, set.PositionFor(comment.Pos(), false).Line)
				site := gosecTarget(file, path.Dir(name), target, comment)
				e.gosec = append(e.gosec, gosecDirective{site: site, line: line, rules: gosecRules(text)})
			}
		}
	}
}

func gosecRules(text string) string {
	match := gosecComment.FindStringSubmatch(strings.TrimSpace(text))
	if match == nil {
		return ""
	}
	rules := strings.Fields(match[1])
	slices.Sort(rules)
	return strings.Join(rules, " ")
}

func gosecTarget(file *ast.File, dir string, target ast.Node, comment *ast.Comment) gosecSite {
	if declaration := gosecPackageConstant(file, comment); declaration != "" {
		return gosecSite{dir: dir, statement: declaration}
	}
	statement, ok := target.(ast.Stmt)
	if !ok {
		return gosecSite{dir: dir}
	}
	return gosecSite{dir: dir, statement: canonicalGoNode(statement)}
}

func gosecPackageConstant(file *ast.File, comment *ast.Comment) string {
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST || comment.Pos() < group.Pos() {
			continue
		}
		if value := gosecConstantSpec(group.Specs, comment); value != nil {
			return canonicalGoNode(&ast.GenDecl{Tok: token.CONST, Specs: []ast.Spec{value}})
		}
	}
	return ""
}

func gosecConstantSpec(specs []ast.Spec, comment *ast.Comment) *ast.ValueSpec {
	for _, item := range specs {
		spec, ok := item.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Comment == nil || !slices.Contains(spec.Comment.List, comment) {
			continue
		}
		return &ast.ValueSpec{Names: spec.Names, Type: spec.Type, Values: spec.Values}
	}
	return nil
}

func canonicalGoNode(node ast.Node) string {
	var out strings.Builder
	if err := format.Node(&out, token.NewFileSet(), node); err != nil {
		return ""
	}
	return out.String()
}

func checkGosecBudget(directives []gosecDirective, budget map[gosecApproval]int) (int, []string) {
	seen := map[gosecApproval]int{}
	ruleCount := 0
	var failures []string
	for _, d := range directives {
		key := gosecApproval{d.site, d.rules}
		want := budget[key]
		switch {
		case d.rules == "":
			failures = append(failures, d.line+" use // #nosec G<rule> -- <reason> with explicit rule IDs")
		case want == 0:
			failures = append(failures, d.line+" gosec suppression has no approved statement and rules in the budget")
		case seen[key] == want:
			failures = append(failures, d.line+" duplicates an approved gosec suppression")
		default:
			seen[key]++
			ruleCount += len(strings.Fields(d.rules))
		}
	}
	slices.Sort(failures)
	return ruleCount, failures
}

func sourceLine(set *token.FileSet, pos token.Pos) string {
	line := set.Position(pos)
	return fmt.Sprintf("%s:%d", line.Filename, line.Line)
}
