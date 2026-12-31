package provider

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

type taintedDeleteTrace struct {
	tfprotov6.ProviderServer
	mu         sync.Mutex
	calls      []*tfprotov6.ApplyResourceChangeRequest
	recordOnly bool
}

func (s *taintedDeleteTrace) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	if req.TypeName == ResourceName(clusterResourceSuffix) {
		s.mu.Lock()
		s.calls = append(s.calls, req)
		s.mu.Unlock()
	}
	if s.recordOnly {
		return &tfprotov6.ApplyResourceChangeResponse{NewState: req.PlannedState}, nil
	}
	return s.ProviderServer.ApplyResourceChange(ctx, req)
}

func TestAccTaintedReplacement_TraceMatchesTheModel(t *testing.T) {
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to trace the CLI")
	}
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	t.Setenv("TF_LOG_PROVIDER", "off")
	w := start(t, ownership.Cluster, ownership.TaintedRow, ownership.FailedCreate, ownership.TokenProof)
	w.cli = cli
	w.skipRefresh = true
	c := w.onTheCLI()
	trace := &taintedDeleteTrace{}
	c.wrap = func(server tfprotov6.ProviderServer) tfprotov6.ProviderServer {
		trace.ProviderServer = server
		return trace
	}
	if _, ok := createRecordKey.get(t.Context(), rawPrivate(w.row.private)); !ok || !w.row.tainted {
		t.Fatal("setup did not save a tainted cluster with private data")
	}
	run := w.core().start()
	model := &taintedDeleteTrace{ProviderServer: run.ps, recordOnly: true}
	run.ps = model
	destroyTainted(run, applied{state: w.row.value, private: w.row.private})

	done := c.apply(t.Context(), w.row)
	if done.failed() || done.row == nil {
		t.Fatalf("the replacement did not finish: %+v", done)
	}
	trace.mu.Lock()
	defer trace.mu.Unlock()
	if len(trace.calls) != 2 {
		t.Fatalf("got %d apply calls, want a destroy followed by a create", len(trace.calls))
	}
	req := trace.calls[0]
	if !run.value(req.PriorState).Equal(w.row.value) || !run.value(req.PlannedState).IsNull() {
		t.Fatal("CLI replacement did not pass the held state to a destroy")
	}
	if len(model.calls) != 1 {
		t.Fatalf("the model sent %d apply calls, want one delete", len(model.calls))
	}
	t.Logf("tainted state private: %d bytes, CLI destroy private: %d bytes, model destroy private: %d bytes",
		len(w.row.private), len(req.PlannedPrivate), len(model.calls[0].PlannedPrivate))
	checkTaintedDeletePrivate(t, req.PlannedPrivate, w.id, w.uid)
	if !bytes.Equal(req.PlannedPrivate, model.calls[0].PlannedPrivate) {
		t.Error("the model and the CLI sent different private data to the delete")
	}
	if !run.value(trace.calls[1].PriorState).IsNull() {
		t.Error("the replacement create got the deleted cluster's state")
	}
}

func checkTaintedDeletePrivate(t *testing.T, planned rawPrivate, id, uid string) {
	t.Helper()
	mark, ok := replacementKey.get(t.Context(), planned)
	if !ok || mark.ID != id || mark.UID != uid || !mark.Failed {
		t.Errorf("the delete did not receive the fresh plan's mark for cluster %q and its failed UID", id)
	}
	if _, ok := createRecordKey.get(t.Context(), planned); ok {
		t.Error("the delete received the old row's private create record")
	}
}
