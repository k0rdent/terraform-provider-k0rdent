// Command release holds the release gates the workflows and make targets
// call:
//
//	go run ./internal/tools/release tag
//	    release-dispatch.yml's tag validation, from its environment
//	go run ./internal/tools/release major TAG [PUBLISHED_TAG...]
//	    the major version gate on its own
//	go run ./internal/tools/release artifacts [DIR]
//	    the layout, checksums and signature of a built release
//	go run ./internal/tools/release signing-key public|secret KEYFILE
//	    the release signing key's dates, algorithm and secret
//	go run ./internal/tools/release signing-reminder DUE_FILE
//	    the one open issue while the signing key is due to rotate
//
// It needs only the standard library, so the jobs that hold a token run no
// module code but this. Each subcommand exits 0 when its check passes, 1
// when it refuses, and 2 on a usage error.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], environ(os.Environ()), os.Stdout, os.Stderr))
}

// env is the environment a subcommand reads, so a test can hand it one.
type env map[string]string

func environ(kvs []string) env {
	e := env{}
	for _, kv := range kvs {
		if k, v, ok := strings.Cut(kv, "="); ok {
			e[k] = v
		}
	}
	return e
}

func run(args []string, e env, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: release tag|major|artifacts|signing-key|signing-reminder ...")
		return 2
	}
	switch args[0] {
	case "tag":
		return validateTag(tagValidation{env: e, gh: execGH(e), out: stdout})
	case "major":
		if len(args) < 2 {
			fmt.Fprintln(stderr, "usage: release major TAG [PUBLISHED_TAG...]")
			return 2
		}
		if majorGate(args[1], args[2:], e["RELEASE_ALLOW_MAJOR"] == "1", stdout, stderr) {
			return 0
		}
		return 1
	case "artifacts":
		dir := "dist"
		if len(args) > 1 {
			dir = args[1]
		}
		if err := validateArtifacts(".", dir, e, stdout); err != nil {
			fmt.Fprintf(stderr, "release artifact validation: %v\n", err)
			return 1
		}
		return 0
	case "signing-key":
		if len(args) != 3 || (args[1] != "public" && args[1] != "secret") {
			fmt.Fprintln(stderr, "usage: release signing-key public|secret KEYFILE")
			return 2
		}
		return checkSigningKey(args[1], args[2], e, stdout, stderr)
	case "signing-reminder":
		if len(args) != 2 {
			fmt.Fprintln(stderr, "usage: release signing-reminder DUE_FILE")
			return 2
		}
		if err := remind(args[1], e, execGH(e), stdout); err != nil {
			fmt.Fprintf(stderr, "signing key reminder: %v\n", err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(stderr, "release: no subcommand %q\n", args[0])
	return 2
}

// gh runs the GitHub CLI with args and returns what it printed.
type gh func(args ...string) ([]byte, error)

func execGH(e env) gh {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command("gh", args...)
		cmd.Env = e.list()
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
		}
		return out, nil
	}
}

func (e env) list() []string {
	var kvs []string
	for k, v := range e {
		kvs = append(kvs, k+"="+v)
	}
	return kvs
}
