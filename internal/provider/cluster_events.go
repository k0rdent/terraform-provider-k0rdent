package provider

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const (
	runtimeEventsShown     = 5
	runtimeEventPageSize   = 500
	runtimeEventPages      = 10
	runtimeEventMessageMax = 512
)

type withRuntimeEvents struct {
	err    error
	quoted string
}

func (e withRuntimeEvents) Error() string { return e.err.Error() + "\n\n" + e.quoted }
func (e withRuntimeEvents) Unwrap() error { return e.err }

func namesExecution(err error, execution string) error {
	if execution == "" {
		return err
	}
	return withRuntimeEvents{err: err, quoted: "The platform's execution id for this operation is " +
		oneLine(execution) + ". Quote it to whoever runs the landscape."}
}

// The wait may have spent ctx's deadline, so this read gets a minute of its own.
func (r *clusterResource) explainFailure(ctx context.Context, target clusterTarget, id string, err error) error {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	quoted, readErr := r.runtimeEvents(readCtx, target, id)
	if readErr != nil {
		tflog.Debug(ctx, "the runtime event log could not be read, so the failure is reported without it",
			map[string]any{nameCluster: id, nameError: redactDiagnosticText(readErr.Error())})
		return err
	}
	return withRuntimeEvents{err: err, quoted: quoted}
}

// explainFailureWithin is explainFailure for a create, whose lookup stays
// inside budget, its `timeouts.create` context. It keeps that context's
// cancellation and its deadline when that comes first, still capped at a
// minute, and it reads nothing once budget is done.
func (r *clusterResource) explainFailureWithin(budget context.Context, target clusterTarget, id string, err error) error {
	if budget.Err() != nil {
		tflog.Debug(budget, "the create's time is spent or the run was interrupted, so the failure is reported without the runtime event log",
			map[string]any{nameCluster: id})
		return err
	}
	readCtx, cancel := context.WithTimeout(budget, time.Minute)
	defer cancel()
	quoted, readErr := r.runtimeEvents(readCtx, target, id)
	if readErr != nil {
		tflog.Debug(budget, "the runtime event log could not be read, so the failure is reported without it",
			map[string]any{nameCluster: id, nameError: redactDiagnosticText(readErr.Error())})
		return err
	}
	return withRuntimeEvents{err: err, quoted: quoted}
}

type runtimeEventScope struct{ Client cluster.RuntimeEventReader }

func (m *Meta) runtimeEventScope() runtimeEventScope {
	return runtimeEventScope{Client: cluster.RuntimeEventReader{Wire: m.Client.ClientInterface}}
}

func (r *clusterResource) runtimeEvents(ctx context.Context, target clusterTarget, id string) (string, error) {
	levels := k0rdent.ClusterRuntimeEventLevelFilter{"warn", nameError}
	params := k0rdent.ListClusterRuntimeEventsParams{
		Limit: new(int32(runtimeEventPageSize)),
		Level: &levels,
	}
	reader := r.meta.runtimeEventScope().Client
	limits := cluster.RuntimeEventTailLimits{Pages: runtimeEventPages, Keep: runtimeEventsShown}
	tail, err := reader.Tail(ctx, target.region, target.project, id, params, limits)
	if err != nil {
		return "", err
	}
	return quoteRuntimeEvents(tail.Events, tail.Matched, tail.MayHaveMore), nil
}

func quoteRuntimeEvents(last []k0rdent.ClusterRuntimeEvent, total int, stopped bool) string {
	if total == 0 {
		return "The platform's runtime event log records no warning or error for this operation."
	}
	var b strings.Builder
	if stopped {
		fmt.Fprintf(&b, "The platform's runtime event log for this operation runs past the %d warnings and "+
			"errors the provider reads. These are the last %d it read, and later ones may follow:", total, len(last))
	} else {
		fmt.Fprintf(&b, "The platform's runtime event log for this operation ends with these warnings and "+
			"errors, the last %d of %d:", len(last), total)
	}
	for _, e := range last {
		b.WriteString("\n  ")
		b.WriteString(runtimeEventLine(e))
	}
	return b.String()
}

func runtimeEventLine(e k0rdent.ClusterRuntimeEvent) string {
	var parts []string
	if e.OccurredAt != nil {
		parts = append(parts, e.OccurredAt.UTC().Format(time.RFC3339))
	}
	if e.Level != nil {
		parts = append(parts, oneLine(string(*e.Level)))
	}
	var where []string
	if e.Component != nil && *e.Component != "" {
		where = append(where, oneLine(string(*e.Component)))
	}
	if e.Stage != nil && *e.Stage != "" {
		where = append(where, oneLine(string(*e.Stage)))
	}
	head := strings.Join(append(parts, strings.Join(where, ", ")), " ")
	message := ""
	if e.Message != nil {
		message = oneLine(*e.Message)
	}
	if len(message) > runtimeEventMessageMax {
		message = strings.ToValidUTF8(message[:runtimeEventMessageMax], "") + "… (truncated)"
	}
	return strings.TrimSpace(head) + ": " + message
}

type eventFollower struct {
	r      *clusterResource
	target clusterTarget
	id     string
	after  *string
	last   *k0rdent.ClusterRuntimeEvent
	off    bool
	// budget, for a create, bounds the failure's event lookup.
	budget context.Context
}

func (f *eventFollower) poll(ctx context.Context) {
	if f.off {
		return
	}
	scope := f.r.meta.runtimeEventScope()
	page, err := scope.Client.ListClusterRuntimeEvents(ctx, f.target.region, f.target.project, f.id,
		&k0rdent.ListClusterRuntimeEventsParams{Limit: new(int32(runtimeEventPageSize)), After: f.after})
	if err != nil {
		f.off = true
		tflog.Debug(ctx, "the runtime event log could not be read, so the wait goes on without it",
			map[string]any{nameCluster: f.id, nameError: redactDiagnosticText(err.Error())})
		return
	}
	for _, e := range page.Events {
		tflog.Info(ctx, "k0rdent: "+redactDiagnosticText(runtimeEventLine(e)), map[string]any{nameCluster: f.id})
		f.last = &e
	}
	if c := page.Cursor; c != nil && *c != "" {
		f.after = c
	}
}

func (f *eventFollower) explainTimeout(err error) error {
	if f.last == nil {
		return err
	}
	return withRuntimeEvents{err: err, quoted: "The platform's last runtime event was:\n  " + runtimeEventLine(*f.last)}
}
