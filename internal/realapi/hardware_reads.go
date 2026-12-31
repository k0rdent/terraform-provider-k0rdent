package realapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// commandError is one error Terraform printed.
type commandError struct {
	at   string // the address it names, or `output "name"`
	text string // on one line
}

var (
	errorAddress = regexp.MustCompile(` with ((?:data\.)?[a-z0-9_]+\.[a-z0-9_]+(?:\["[^"]*"\]|\[\d+\])?),`)
	errorOutput  = regexp.MustCompile(`, in (output "[a-z0-9_]+"):`)
	platformCode = regexp.MustCompile(`The platform answered (\d{3})\b`)
)

// commandErrors reads the errors out of a command's log.
func commandErrors(log string) []commandError {
	_, rest, found := strings.Cut(strings.NewReplacer("│", " ", "╷", " ", "╵", " ").Replace(log), "Error: ")
	if !found {
		return nil
	}
	var all []commandError
	for block := range strings.SplitSeq(rest, "Error: ") {
		e := commandError{text: strings.Join(strings.Fields(block), " ")}
		if m := errorAddress.FindStringSubmatch(e.text); m != nil {
			e.at = m[1]
		} else if m := errorOutput.FindStringSubmatch(e.text); m != nil {
			e.at = m[1]
		}
		all = append(all, e)
	}
	return all
}

// brief returns the error's location, opening words, and platform code if
// present.
func (e commandError) brief() string {
	said, _, _ := strings.Cut(e.text, " with ")
	said, _, _ = strings.Cut(said, " on ")
	if m := platformCode.FindString(e.text); m != "" {
		said += ". " + m
	}
	return e.at + ": " + said
}

// passing checks for a temporary server error, rate limit, or broken
// connection.
func (e commandError) passing() bool {
	if m := platformCode.FindStringSubmatch(e.text); m != nil {
		code, err := strconv.Atoi(m[1])
		return err == nil && passingStatus(code)
	}
	return slices.ContainsFunc([]string{"EOF", "timeout", "Client.Timeout", "deadline exceeded", "connection refused", "connection reset", "broken pipe", "no such host"},
		func(cause string) bool { return strings.Contains(e.text, cause) })
}

func passingStatus(code int) bool {
	return code >= http.StatusInternalServerError || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// lateVPC says whether the error comes from a VPC the platform doesn't show
// yet, in its list or by its name.
func (e commandError) lateVPC() bool {
	switch e.at {
	case `output "cluster"`:
		return strings.Contains(e.text, "list of VPCs")
	case `data.k0rdent_vpc.owned["cluster"]`, `data.k0rdent_vpc.owned["hosts"]`:
		return strings.Contains(e.text, "The platform answered 404") || strings.Contains(e.text, "Missing required argument") || strings.Contains(e.text, "No such VPC")
	default:
		return false
	}
}

// passingErrors returns the error messages only if every error is transient.
// Eligible errors are failed reads the platform couldn't answer and VPCs that
// aren't visible yet. For commands that make changes, only data source reads
// qualify.
func passingErrors(log string, changes bool) []string {
	var said []string
	for _, e := range commandErrors(log) {
		read := strings.HasPrefix(e.at, "data.") || !changes && (strings.HasPrefix(e.text, "Could not read") || strings.HasPrefix(e.text, "Could not list"))
		if !e.lateVPC() && (!read || !e.passing()) {
			return nil
		}
		said = append(said, e.brief())
	}
	return said
}

const (
	vpcRetryCluster = "cluster"
	vpcRetryGroup   = "instance_group"
)

func vpcRetryOwners(diagnostics []commandError) []string {
	var owners []string
	for _, diagnostic := range diagnostics {
		if !diagnostic.lateVPC() {
			continue
		}
		switch diagnostic.at {
		case `output "cluster"`:
			return []string{vpcRetryCluster, vpcRetryGroup}
		case `data.k0rdent_vpc.owned["cluster"]`:
			owners = append(owners, vpcRetryCluster)
		case `data.k0rdent_vpc.owned["hosts"]`:
			owners = append(owners, vpcRetryGroup)
		}
	}
	return slices.Compact(owners)
}

type vpcRetryOwner struct {
	kind, id, uid, vpc, region, project string
}

func vpcOwnersInState(root jsonModule, needed []string) []vpcRetryOwner {
	var owners []vpcRetryOwner
	for _, r := range root.Resources {
		var kind string
		switch r.Address {
		case "k0rdent_kubernetes_cluster.this[0]":
			kind = vpcRetryCluster
		case "k0rdent_instance_group.this[0]":
			kind = vpcRetryGroup
		}
		if r.Mode == "managed" && slices.Contains(needed, kind) {
			owners = append(owners, vpcRetryOwner{kind: kind, id: text(r.Values["id"]), uid: text(r.Values["uid"]),
				vpc: text(r.Values["vpc"]), region: text(r.Values["region"]), project: text(r.Values["project"])})
		}
	}
	return owners
}

func (r *tfRun) verifyVPCRetry(ctx context.Context, sub, log string, needed []string) error {
	state, err := showState(r, sub)
	if err != nil {
		return errors.New("could not read the saved VPC owners from Terraform state")
	}
	owners := vpcOwnersInState(state.Values.RootModule, needed)
	if len(owners) == 0 {
		return errors.New("no matching managed cluster or instance group in Terraform state")
	}
	environment := slices.Clone(r.env)
	if r.sweepEndpoint != "" {
		environment = append(environment, envVar("ENDPOINT")+"="+r.sweepEndpoint)
	}
	api, err := walkthroughClient(environment)
	if err != nil {
		return errors.New("could not open a client to read the VPC owners")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var lines []string
	for _, owner := range owners {
		line, checkErr := owner.verify(ctx, api)
		if checkErr != nil {
			return checkErr
		}
		lines = append(lines, line)
	}
	name := strings.TrimSuffix(filepath.Base(log), ".log") + "-vpc-retry.log"
	f, err := openRunFile(r.dir, name, os.O_CREATE|os.O_APPEND|os.O_WRONLY)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, strings.Join(lines, "\n"))
	return errors.Join(err, f.Close())
}

func (o vpcRetryOwner) verify(ctx context.Context, api *k0rdent.ClientWithResponses) (string, error) {
	if o.id == "" || o.uid == "" || o.region == "" || o.project == "" {
		return "", errors.New("a VPC owner in Terraform state lacks its ID, UID, region or project")
	}
	kind := objectCluster
	if o.kind == vpcRetryGroup {
		kind = objectGroup
	}
	var owner struct{ UID string }
	object := madeObject{kind: kind, id: o.id}
	if err := getInto(ctx, &owner, object.read(api, o.region, o.project)); err != nil || owner.UID != o.uid {
		return "", fmt.Errorf("could not verify the UID of %s %s in region %s, project %s", kind, o.id, o.region, o.project)
	}
	ids, err := readOwnedVPCs(ctx, api, o.region, o.project, o.kind, o.uid)
	if err != nil {
		return "", fmt.Errorf("could not read the VPCs of %s %s in region %s, project %s", kind, o.id, o.region, o.project)
	}
	if len(ids) != 0 && o.vpc != "" && !slices.Contains(ids, o.vpc) {
		return "", fmt.Errorf("the platform lists different VPCs for %s %s than Terraform state does", kind, o.id)
	}
	return fmt.Sprintf("verified %s %s, UID %s, in region %s, project %s. Saved VPC %q. Platform lists %q",
		kind, o.id, o.uid, o.region, o.project, o.vpc, ids), nil
}
