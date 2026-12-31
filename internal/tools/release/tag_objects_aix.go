package main

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/execpath"
)

const (
	warnAmbiguousRefs   = "core.warnAmbiguousRefs=true"
	ignoreAmbiguousRefs = "core.warnAmbiguousRefs=false"
)

// Git warns about ambiguous refs and picks one anyway. The release gate refuses them.
func (v tagValidation) runGit(cmd *exec.Cmd) (string, error) {
	if len(cmd.Args) < 4 || cmd.Args[0] != "git" || cmd.Args[1] != "-c" ||
		(cmd.Args[2] != warnAmbiguousRefs && cmd.Args[2] != ignoreAmbiguousRefs) {
		return "", errors.New("expected git -c core.warnAmbiguousRefs=true or false before the tag operation")
	}
	if err := execpath.CheckGitOperation(cmd.Args[3:]); err != nil {
		return "", err
	}
	if err := execpath.Pin(cmd); err != nil {
		return "", err
	}
	cmd.Dir = v.dir
	cmd.Env = append(releaseCheckoutGitEnv(cmd.Environ()), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if strings.Contains(stderr.String(), "is ambiguous") {
		return "", fmt.Errorf("git %s: %w", strings.Join(cmd.Args[3:], " "), errAmbiguousRef)
	}
	return strings.TrimSpace(string(out)), err
}

func (v tagValidation) firstParentHistory(ref string) (string, error) {
	// Require the exact branch to exist before Git interprets the ref as a revision.
	// #nosec G204 -- runGit checks the operation and pins the selected Git path to an absolute regular file. The ambiguity setting is fixed and the full branch ref follows --.
	if _, err := v.runGit(exec.Command("git", "-c", warnAmbiguousRefs, "show-ref", "--verify", "--quiet", "--", ref)); err != nil {
		return "", err
	}
	// #nosec G204 -- runGit checks the operation and pins the selected Git path to an absolute regular file. The exact branch was checked by show-ref and is one revision after --end-of-options.
	history, err := v.runGit(exec.Command("git", "-c", warnAmbiguousRefs, "rev-list", "--first-parent", "--end-of-options", ref, "--"))
	if errors.Is(err, errAmbiguousRef) {
		return "", fmt.Errorf("git rev-list --first-parent %s: %w", ref, errAmbiguousRef)
	}
	return history, err
}

func (v tagValidation) tagCommit(tag string) (string, error) {
	return v.resolveTagObject(tag, true)
}

func (v tagValidation) tagObjectID(tag string) (string, error) {
	return v.resolveTagObject(tag, false)
}

func (v tagValidation) resolveTagObject(tag string, commit bool) (string, error) {
	peel := ""
	if commit {
		peel = "^{commit}"
	}
	// #nosec G204 -- runGit checks the operation and pins Git. Callers select the tag object or its commit through a fixed suffix, in a single revision after --end-of-options.
	id, err := v.runGit(exec.Command("git", "-c", warnAmbiguousRefs, "rev-parse", "--verify", "--quiet", "--end-of-options", tagRefPrefix+tag+peel))
	if err != nil {
		return "", err
	}
	return execpath.GitObjectID(id)
}

func (v tagValidation) firstParentFromHash(hash string) (string, error) {
	if _, err := execpath.GitObjectID(hash); err != nil {
		return "", err
	}
	// #nosec G204 -- GitObjectID checks the full hex commit hash. runGit checks the ambiguity setting and operation, then pins the selected Git path to an absolute regular file.
	return v.runGit(exec.Command("git", "-c", ignoreAmbiguousRefs, "rev-list", "--first-parent", hash, "--"))
}

func (v tagValidation) tagAncestor(commit, head string) bool {
	// #nosec G204 -- runGit checks the operation and pins the selected Git path to an absolute regular file. The two revisions follow -- and the command is restricted to an ancestry check.
	_, err := v.runGit(exec.Command("git", "-c", ignoreAmbiguousRefs, "merge-base", "--is-ancestor", "--", commit, head))
	return err == nil
}
