package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

func main() {
	os.Exit(run(os.Args[1:], environ(os.Environ()), os.Stdout, os.Stderr))
}

type env = cliout.Env

var environ = cliout.Environ

func run(args []string, e env, stdout, stderr io.Writer) int {
	return cliout.Run(args, e, stdout, stderr, subcommand)
}

func subcommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) == 0 {
		stderr.Println("usage: release tag|proof|proof-commit|artifacts|signatures|signing-reminder|hardware|kind|kind-pipeline-fixture ...")
		return 2
	}
	switch args[0] {
	case "tag":
		return validateTag(tagValidation{env: e, gh: execGH(e), out: stdout})
	case "proof":
		return verifyProofCommand(args[1:], e, stdout, stderr)
	case "proof-commit":
		return verifyProofCommitCommand(args[1:], e, "", execGHWithStderr(e, io.Discard), stdout, stderr)
	case proofHardware:
		return runReleaseCheck(args, e, stdout, stderr, startHardwareRelease)
	case "kind":
		return runReleaseCheck(args, e, stdout, stderr, startKindRelease)
	case "kind-api-check":
		return runReleaseCheck(args, e, stdout, stderr, runKindAPICheck)
	case "kind-pipeline-fixture":
		return runReleaseCheckCommand(args[0], e, stdout, stderr, func(ctx context.Context, e env, out io.Writer) error {
			return runKindPipelineFixtureCommand(ctx, args[1:], e, out)
		})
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

func runReleaseCheck(args []string, e env, stdout, stderr *cliout.Writer, verify func(context.Context, env, io.Writer) error) int {
	if len(args) != 1 {
		stderr.Printf("usage: release %s\n", args[0])
		return 2
	}
	return runReleaseCheckCommand(args[0], e, stdout, stderr, verify)
}

func runReleaseCheckCommand(name string, e env, stdout, stderr *cliout.Writer, verify func(context.Context, env, io.Writer) error) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := verify(ctx, e, stdout); err != nil {
		stderr.Printf("release %s: %v\n", name, err)
		return 1
	}
	return 0
}

type gh func(args ...string) ([]byte, error)

func execGH(e env) gh {
	return execGHWithStderr(e, os.Stderr)
}

func execGHWithStderr(e env, stderr io.Writer) gh {
	return func(args ...string) ([]byte, error) {
		cmd := exec.Command("gh", args...)
		cmd.Env = e.List()
		cmd.Stderr = stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("gh %s: %w", strings.Join(args, " "), err)
		}
		return out, nil
	}
}
