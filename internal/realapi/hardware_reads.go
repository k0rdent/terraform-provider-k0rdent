package realapi

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	owned := strings.HasPrefix(e.at, "data."+resourceName("vpc")+".owned[")
	return e.at == `output "cluster"` && strings.Contains(e.text, "list of VPCs") ||
		owned && (strings.Contains(e.text, "The platform answered 404") || strings.Contains(e.text, "Missing required argument") || strings.Contains(e.text, "No such VPC"))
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
