package execpath

import (
	"strings"
	"testing"
)

func TestCheckGitOperation(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		nil, {"ls-tree", "HEAD"}, {"checkout-index", "--all"}, {"send-pack", "origin"},
		{"grep", "hi"}, {"grep", "-iOecho", "hi"}, {"grep", "-Oecho", "hi"}, {"grep", "-O", "echo", "hi"},
		{"grep", "--open-files-in-pager=x", "hi"},
		{"diff", "-zOecho"}, {"diff", "-Oecho"}, {"diff", "-O", "echo"},
		{"diff", "--open-files-in-pager=x"}, {"diff", "--open-files-in-p=x"},
		{"archive", "--remote=origin"}, {"archive", "--exec=helper"}, {"archive", "--rem=origin"},
		{"archive", "--exec", "helper"}, {"archive", "--upload-pack=helper"}, {"archive", "--upload-pack", "helper"},
		{"archive", "--receive-pack=helper"}, {"archive", "--receive-pack", "helper"},
		{"archive", "-o", "out.tar"}, {"archive", "-oout.tar"}, {"archive", "-voout.tar"},
		{"archive", "--output=out.tar"}, {"archive", "--format=custom"}, {"log", "--output=result"},
		{"-c", "core.warnAmbiguousRefs=true", "rev-parse"}, {"--config-env=core.warnAmbiguousRefs=VAR", "rev-parse"},
		{"log", "-c", "HEAD"}, {"log", "-ccore.warnAmbiguousRefs=true"}, {"log", "--config-env=core.warnAmbiguousRefs=VAR"},
		{"diff", "--ext-diff"}, {"diff", "--textconv"}, {"cat-file", "--filters"}, {"log", "--show-signature"},
		{"ls-files", "--cach"}, {"ls-files", "--debug"}, {"ls-files", "--end-of-options", "-Oecho"},
		{"ls-files", "-zq"}, {"diff-tree", "-rz"}, {"diff", "-Mz"}, {"rev-list", "-n1Oecho"},
		{"rev-list", "-n", "--"}, {"rev-list", "-n", "--output=result"}, {"rev-list", "-n"},
		{"log", "--format", "%s"}, {"for-each-ref", "--contains", "HEAD"},
	} {
		if err := CheckGitOperation(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	for _, args := range [][]string{
		{"archive", "HEAD"}, {"diff", "--no-ext-diff", "HEAD", "--", "--output=literal"},
		{"rev-parse", "--verify", "--end-of-options", "--exec=value"},
		{"ls-files", "-zz", "--", "-zq"}, {"diff", "-zM90.5%", "HEAD", "--", "."},
		{"rev-list", "--parents", "-n", "1", "HEAD"}, {"rev-list", "--parents", "-n1", "HEAD"},
		{"rev-list", "-n", "-1", "HEAD"},
		{"log", "-1", "--format=%s", "HEAD"}, {"for-each-ref", "--contains=HEAD", "--format=%(refname)"},
	} {
		if err := CheckGitOperation(args); err != nil {
			t.Errorf("rejected %q: %v", args, err)
		}
	}
}

func TestGitObjectIDs(t *testing.T) {
	t.Parallel()
	short, long := strings.Repeat("a1", 20), strings.Repeat("b2", 32)
	ids, err := GitObjectIDs(short + " " + long + "\n")
	if err != nil || len(ids) != 2 || ids[0] != short || ids[1] != long {
		t.Fatalf("GitObjectIDs = %q, %v", ids, err)
	}
	for _, value := range []string{"", short[:39], strings.Repeat("g", 40), short + " " + long} {
		if _, err := GitObjectID(value); err == nil {
			t.Errorf("accepted invalid object ID %q", value)
		}
	}
}
