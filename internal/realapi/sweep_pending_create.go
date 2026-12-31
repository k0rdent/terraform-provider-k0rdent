package realapi

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	sweepCreatePending  = "create-pending"
	sweepCreateAnswered = "create-answered"
	sweepCreateReviewed = "create-reviewed"
)

type sweepPendingCreates map[string]string

func (p sweepPendingCreates) readLine(list *HardwareSweepList, line string) error {
	record, whole := strings.CutSuffix(line, "\n")
	fields := strings.Split(record, "\t")
	if !whole || strings.HasSuffix(record, "!torn") {
		return list.readLine(line)
	}
	switch fields[0] {
	case sweepCreatePending:
		if len(fields) != 3 || !validSweepFields(fields) || p[fields[1]] != "" {
			return fmt.Errorf("invalid pending create record")
		}
		p[fields[1]] = fields[2]
	case sweepCreateAnswered:
		if len(fields) != 2 || p[fields[1]] == "" {
			return fmt.Errorf("invalid answered create record")
		}
		delete(p, fields[1])
	case sweepCreateReviewed:
		if len(fields) != 3 || !validSweepFields(fields) || p[fields[1]] == "" {
			return fmt.Errorf("invalid reviewed create record")
		}
		delete(p, fields[1])
	default:
		return list.readLine(line)
	}
	return nil
}

func (p sweepPendingCreates) unresolved() []string {
	var result []string
	for key, collection := range p {
		result = append(result, fmt.Sprintf("no confirmed answer to POST %s (receipt %s). See hardware-sweep-review in TESTING.md", collection, key))
	}
	slices.Sort(result)
	return result
}

type sweepCreateReceipt struct {
	key        string
	collection *url.URL
	list       SweepList
}

type sweepCreateReceiptKey struct{}

// RecordSweepCreateRequest records a create before forwarding it to the API.
func RecordSweepCreateRequest(list SweepList, req *http.Request) (*http.Request, error) {
	if list.Path == "" || req.Method != http.MethodPost {
		return req, nil
	}
	o := sweepCreateCollection(req.URL, "")
	if o.Kind == "" {
		return req, nil
	}
	receipt := sweepCreateReceipt{key: rand.Text(), collection: req.URL, list: list}
	path := req.URL.EscapedPath()
	fields := []string{sweepCreatePending, receipt.key, path}
	if !validSweepFields(fields) {
		return nil, fmt.Errorf(LostCreate+": invalid create path %q", path)
	}
	proof, err := sweepCreateProofLine(o, req, receipt.key)
	if err != nil {
		return nil, fmt.Errorf(LostCreate+": %w", err)
	}
	record := strings.Join(fields, "\t")
	if proof != "" {
		record += "\n" + proof
	}
	if err := appendCheckedSweepLine(list, record, nil); err != nil {
		return nil, fmt.Errorf(LostCreate+": record POST %s before sending: %w", path, err)
	}
	return req.WithContext(context.WithValue(req.Context(), sweepCreateReceiptKey{}, receipt)), nil
}

// RecordSweepCreateAnswer saves confirmed ownership and closes the pending entry.
func RecordSweepCreateAnswer(resp *http.Response) error {
	receipt, ok := resp.Request.Context().Value(sweepCreateReceiptKey{}).(sweepCreateReceipt)
	if !ok {
		return nil
	}
	// A gateway error can follow a committed create. Keep the pending record
	// even if a later inventory read happens to omit the object.
	code := resp.StatusCode
	if code < 200 || code >= 500 || code == http.StatusRequestTimeout || (code >= 300 && code < 400) {
		return nil
	}
	// The upstream can have its own base path. Use the original API path to
	// identify the collection, and keep the upstream response body for Terraform.
	original := resp.Request
	request := *original
	request.URL = receipt.collection
	resp.Request = &request
	err := recordCreate(receipt.list, resp, &url.URL{})
	resp.Request = original
	if err != nil {
		return err
	}
	if err := appendSweepLine(receipt.list, sweepCreateAnswered, receipt.key); err != nil {
		return fmt.Errorf(LostCreate+": close the record for POST %s: %w", receipt.collection.EscapedPath(), err)
	}
	return nil
}

// BindSweepRecorder gives the run a private path on its loopback recorder.
func BindSweepRecorder(handler http.Handler) (string, http.Handler) {
	prefix := "/sweep-" + rand.Text()
	stripped := http.StripPrefix(prefix, handler)
	return prefix, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.URL.EscapedPath(), prefix+"/") {
			http.Error(w, "request refused by the sweep recorder", http.StatusForbidden)
			return
		}
		stripped.ServeHTTP(w, req)
	})
}
