package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
)

func pipelineRecorderClient(req *http.Request) bool {
	local, ok := req.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && req.Host == local.String() && req.Header.Get("Origin") == "" &&
		req.Header.Get("Sec-Fetch-Mode") == "" && req.Header.Get("Sec-Fetch-Site") == ""
}

func (r *pipelineRecorder) recordResponse(resp *http.Response) error {
	gate, err := r.editAndRecord(resp)
	if gate != nil {
		close(gate.accepted)
		<-gate.release
	}
	return err
}

func (r *pipelineRecorder) editAndRecord(resp *http.Response) (*pipelineResponseGate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	index, ok := pipelineRequestRow(resp.Request)
	if !ok {
		r.rows = append(r.rows, pipelineRequest{method: resp.Request.Method, path: resp.Request.URL.Path})
		index = len(r.rows) - 1
	}
	r.rows[index].status = resp.StatusCode
	if r.responseEdit != nil {
		if err := r.responseEdit(resp); err != nil {
			return nil, err
		}
		r.rows[index].status = resp.StatusCode
	}
	row := r.rows[index]
	gate := r.responseGate
	if gate == nil || !gate.matches(row) {
		return nil, nil
	}
	r.responseGate = nil
	return gate, nil
}

func (r *pipelineRecorder) setResponseEdit(edit func(*http.Response) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.responseEdit = edit
}

func (p *pipelineRun) editReads(edit func(map[string]any) int) {
	if edit == nil {
		p.recorder.setResponseEdit(nil)
		return
	}
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		return editClusterRead(resp, p.path, edit)
	})
}

func pipelineResponseIs(resp *http.Response, method, path string, status int) bool {
	return resp.Request.Method == method && resp.Request.URL.Path == path && resp.StatusCode == status
}

func editPipelineResponseBody(resp *http.Response, edit func(map[string]any)) error {
	original := resp.Body
	defer original.Close()
	var row map[string]any
	if err := json.NewDecoder(original).Decode(&row); err != nil {
		return err
	}
	edit(row)
	return rewriteResponse(resp, resp.StatusCode, row)
}

func pipelineFixtureError(resp *http.Response, status int, reason, message string) error {
	defer resp.Body.Close()
	return rewriteResponse(resp, status, map[string]any{
		"error": map[string]any{"code": status, "reason": reason, "message": message},
	})
}

type pipelineCreateRewrite struct {
	id          string
	displayName string
	hits        int
}

func (r *pipelineRecorder) failFirstCreate(id string) {
	r.failFirstCreateWithName(id, createFails)
}

func (r *pipelineRecorder) failFirstCreateWithName(id, displayName string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.firstCreate = &pipelineCreateRewrite{id: id, displayName: displayName}
}

func (r *pipelineRecorder) failedCreates() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.firstCreate.hits
}

func (r *pipelineRecorder) rewriteCreate(req *http.Request) error {
	if req.Method != http.MethodPost || req.URL.Path != clusterCollection {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fixture := r.firstCreate
	if fixture == nil || fixture.hits != 0 {
		return nil
	}
	original := req.Body
	defer original.Close()
	body, err := io.ReadAll(original)
	if err != nil {
		return err
	}
	var row map[string]any
	if unmarshalErr := json.Unmarshal(body, &row); unmarshalErr != nil {
		return unmarshalErr
	}
	if row["id"] == fixture.id {
		row["displayName"] = fixture.displayName
		body, err = json.Marshal(row)
		if err != nil {
			return err
		}
		fixture.hits++
	}
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", fmt.Sprint(len(body)))
	return nil
}

func pipelineString(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func (gate *pipelineResponseGate) matches(row pipelineRequest) bool {
	if gate.after != "" {
		if row.path == gate.after && row.method == http.MethodGet && row.status == http.StatusOK {
			gate.after = ""
		}
		return false
	}
	if gate.method != "" && gate.method != row.method || gate.path != row.path || row.status < 200 || row.status >= 300 {
		return false
	}
	if gate.skip > 0 {
		gate.skip--
		return false
	}
	return true
}
