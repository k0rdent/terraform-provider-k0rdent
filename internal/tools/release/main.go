// Command release holds the release gates the workflows and make targets
// call:
//
//	go run ./internal/tools/release tag
//	    release-dispatch.yml's tag validation, from its environment
//	go run ./internal/tools/release artifacts [DIR]
//	    the layout, checksums and signature of a built release
//	go run ./internal/tools/release signatures BASE..HEAD
//	    verify each commit signature with GitHub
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
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

const signingKeySecretMode = "secret"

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
	out, errOut := cliout.New(stdout), cliout.New(stderr)
	code := subcommand(args, e, out, errOut)
	if err := errors.Join(out.Err(), errOut.Err()); err != nil && code == 0 {
		errOut.Printf("release: write the output: %v\n", err)
		return 1
	}
	return code
}

// subcommand runs the one args names and returns its exit code.
func subcommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) == 0 {
		stderr.Println("usage: release tag|artifacts|signatures|signing-key|signing-reminder ...")
		return 2
	}
	switch args[0] {
	case "tag":
		return validateTag(tagValidation{env: e, gh: execGH(e), out: stdout})
	case "artifacts":
		dir := "dist"
		if len(args) > 1 {
			dir = args[1]
		}
		if err := validateArtifacts(".", dir, e, stdout); err != nil {
			stderr.Printf("release artifact validation: %v\n", err)
			return 1
		}
		return 0
	case "signatures":
		if len(args) != 2 || args[1] == "" {
			stderr.Println("usage: release signatures <base>..<head>")
			return 2
		}
		return verifySignatures("", args[1], signatureRepo(e), execGHWithStderr(e, io.Discard), stdout, stderr)
	case "signing-key":
		if len(args) != 3 || (args[1] != "public" && args[1] != signingKeySecretMode) {
			stderr.Println("usage: release signing-key public|secret KEYFILE")
			return 2
		}
		return checkSigningKey(args[1], args[2], e, stdout, stderr)
	case "signing-reminder":
		if len(args) != 2 {
			stderr.Println("usage: release signing-reminder DUE_FILE")
			return 2
		}
		if err := remind(args[1], e, execGH(e), stdout); err != nil {
			stderr.Printf("signing key reminder: %v\n", err)
			return 1
		}
		return 0
	}
	stderr.Printf("release: no subcommand %q\n", args[0])
	return 2
}

// gh runs the GitHub CLI with args and returns what it printed.
type gh func(args ...string) ([]byte, error)

func execGH(e env) gh {
	return execGHWithStderr(e, os.Stderr)
}

func execGHWithStderr(e env, stderr io.Writer) gh {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command("gh", args...)
		cmd.Env = e.list()
		cmd.Stderr = stderr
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
