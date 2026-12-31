package main

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindtarget"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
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
		stderr.Println("usage: release tag|registry-install|proof|proof-commit|record-binaries|artifacts|signatures|signing-reminder|hardware|hardware-quota|hardware-sweep-review|kind|kind-pipeline-fixture ...")
		return 2
	}
	switch args[0] {
	case "registry-install":
		return registryInstall(args[1:], stdout, stderr)
	case "tag":
		return validateTag(tagValidation{env: e, gh: githubQueries(e), out: stdout})
	case "proof":
		return verifyProofCommand(args[1:], e, stdout, stderr)
	case "proof-commit":
		return verifyProofCommitCommand(args[1:], e, "", githubQueries(e), stdout, stderr)
	case "record-binaries":
		return recordBinariesCommand(args, stderr)
	case "artifacts":
		return artifactsCommand(args, e, stdout, stderr)
	case "signatures":
		return signaturesCommand(args, e, stdout, stderr)
	case "signing-reminder":
		return signingReminderCommand(args, e, stdout, stderr)
	}
	return releaseCheckSubcommand(args, e, stdout, stderr)
}

func releaseCheckSubcommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	switch args[0] {
	case proofHardware:
		return runReleaseCheck(args, e, stdout, stderr, startHardwareRelease)
	case "hardware-quota":
		return runReleaseCheck(args, e, stdout, stderr, showQuota)
	case "hardware-sweep-review":
		return reviewHardwareSweep(args[1:], e, stdout, stderr)
	case "kind":
		return runReleaseCheck(args, e, stdout, stderr, startKindRelease)
	case kindPartCommand:
		if len(args) != 3 {
			stderr.Printf("usage: release %s CLI/VERSION PART\n", kindPartCommand)
			return 2
		}
		return runReleaseCheckCommand(args[0], e, stdout, stderr, func(ctx context.Context, e env, out io.Writer) error {
			return runKindHere(ctx, e, out, &releaseStep{args[1], args[2]})
		})
	case kindTerraformCommand:
		return kindTerraform(args[1:], e, stderr)
	case "kind-api-check":
		return runReleaseCheck(args, e, stdout, stderr, runKindAPICheck)
	case "kind-pipeline-check":
		return checkKindPipelineTarget(e, stderr)
	case "kind-pipeline-fixture":
		delete(e, realapi.StackShared)
		return runReleaseCheckCommand(args[0], e, stdout, stderr, func(ctx context.Context, e env, out io.Writer) error {
			return runKindPipelineFixtureCommand(ctx, args[1:], e, out)
		})
	}
	stderr.Printf("release: no subcommand %q\n", args[0])
	return 2
}

func checkKindPipelineTarget(e env, stderr *cliout.Writer) int {
	if !kindtarget.IsLocalPipeline(e["K0RDENT_ENDPOINT"], e["REAL_API_KUBE_CONTEXT"]) {
		stderr.Println("kind pipeline checks require a loopback HTTP gateway and a kind kube context")
		return 1
	}
	return 0
}

func recordBinariesCommand(args []string, stderr *cliout.Writer) int {
	if len(args) != 4 {
		stderr.Println("usage: release record-binaries DIST VERSION MANIFEST")
		return 2
	}
	if err := recordReleaseBinaryHashes(args[1], args[2], args[3]); err != nil {
		stderr.Printf("record release binaries: %v\n", err)
		return 1
	}
	return 0
}

func artifactsCommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	dir := "dist"
	if len(args) > 1 {
		dir = args[1]
	}
	if err := validateArtifacts(".", dir, e, stdout); err != nil {
		stderr.Printf("release artifact validation: %v\n", err)
		return 1
	}
	return 0
}

func signaturesCommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) != 2 || args[1] == "" {
		stderr.Println("usage: release signatures <base>..<head>")
		return 2
	}
	return verifySignatures("", args[1], signatureRepo(e), githubQueries(e), stdout, stderr)
}

func signingReminderCommand(args []string, e env, stdout, stderr *cliout.Writer) int {
	if len(args) != 2 {
		stderr.Println("usage: release signing-reminder DUE_FILE")
		return 2
	}
	if err := remind(args[1], e, githubQueries(e), stdout); err != nil {
		stderr.Printf("signing key reminder: %v\n", err)
		return 1
	}
	return 0
}

func runReleaseCheck(args []string, e env, stdout, stderr *cliout.Writer, verify func(context.Context, env, io.Writer) error) int {
	if len(args) != 1 {
		stderr.Printf("usage: release %s\n", args[0])
		return 2
	}
	return runReleaseCheckCommand(args[0], e, stdout, stderr, verify)
}

func runReleaseCheckCommand(name string, e env, stdout, stderr *cliout.Writer, verify func(context.Context, env, io.Writer) error) int {
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-interrupted.Done()
		// Restore default signal handling before Terraform sees cancellation.
		stop()
		cancel()
	}()
	if err := verify(ctx, e, stdout); err != nil {
		stderr.Printf("release %s: %v\n", name, err)
		return 1
	}
	return 0
}

type gh func(args ...string) ([]byte, error)
