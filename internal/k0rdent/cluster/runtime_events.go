package cluster

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// RuntimeEventReader reads cluster runtime events through a generated wire
// client. Policy controls retries and request timeouts.
type RuntimeEventReader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// RuntimeEventTail is the retained end of an event stream: the kept events, the
// number of matching events seen, and whether unread pages may remain.
type RuntimeEventTail struct {
	Events      []k0rdent.ClusterRuntimeEvent
	Matched     int
	MayHaveMore bool
}

// RuntimeEventTailLimits bounds a tail read by the number of pages to read and
// the number of events to keep.
type RuntimeEventTailLimits struct {
	Pages int
	Keep  int
}

// Tail keeps the last matching events read and stops at a short page or the page limit.
func (r RuntimeEventReader) Tail(ctx context.Context, region, project, id string, query k0rdent.ListClusterRuntimeEventsParams, limits RuntimeEventTailLimits, edits ...k0rdent.RequestEditorFn) (RuntimeEventTail, error) {
	if query.Limit == nil || *query.Limit <= 0 || limits.Pages < 1 || limits.Keep < 1 {
		return RuntimeEventTail{}, k0rdent.NewRequestError("listClusterRuntimeEvents", errors.New("event tail needs positive page size, page count, and event count"))
	}
	var tail RuntimeEventTail
	for page, err := range r.Pages(ctx, region, project, id, &query, edits...) {
		if err != nil {
			return RuntimeEventTail{}, err
		}
		tail.add(page.Events, query.Level, limits.Keep)
		if len(page.Events) < int(*query.Limit) {
			break
		}
		limits.Pages--
		if limits.Pages == 0 {
			tail.MayHaveMore = page.Cursor != nil && *page.Cursor != ""
			break
		}
	}
	return tail, nil
}

func (t *RuntimeEventTail) add(events []k0rdent.ClusterRuntimeEvent, filter *k0rdent.ClusterRuntimeEventLevelFilter, keep int) {
	for _, event := range events {
		if filter != nil && len(*filter) > 0 && (event.Level == nil || !slices.Contains(*filter, string(*event.Level))) {
			continue
		}
		t.Events = append(t.Events, event)
		t.Matched++
	}
	if over := len(t.Events) - keep; over > 0 {
		t.Events = t.Events[over:]
	}
}

// ListClusterRuntimeEvents reads one page of runtime events. It fails when the
// reply omits the events array.
func (r RuntimeEventReader) ListClusterRuntimeEvents(ctx context.Context, region, project, id string, params *k0rdent.ListClusterRuntimeEventsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.ClusterRuntimeEventList, error) {
	return behavior.CallPage(ctx, r.Policy, "listClusterRuntimeEvents", "events",
		func(page k0rdent.ClusterRuntimeEventList) bool { return page.Events != nil },
		func(ctx context.Context) (*http.Response, error) {
			return r.Wire.ListClusterRuntimeEvents(ctx, region, project, id, params, edits...)
		}, http.StatusOK)
}

// Pages iterates runtime event pages, starting after params.After when it is set
// and following the cursor the server reports. The sequence yields an error and
// stops when a page cannot be read, a cursor repeats, or the shared page budget
// is spent.
func (r RuntimeEventReader) Pages(ctx context.Context, region, project, id string, params *k0rdent.ListClusterRuntimeEventsParams, edits ...k0rdent.RequestEditorFn) iter.Seq2[k0rdent.ClusterRuntimeEventList, error] {
	var query k0rdent.ListClusterRuntimeEventsParams
	if params != nil {
		query = *params
	}
	var start string
	if query.After != nil {
		start = *query.After
	}
	return behavior.CursorItems(ctx, start, func(ctx context.Context, cursor string) ([]k0rdent.ClusterRuntimeEventList, string, error) {
		next := query
		if cursor != start || query.After != nil {
			next.After = &cursor
		}
		page, err := r.ListClusterRuntimeEvents(ctx, region, project, id, &next, edits...)
		if err != nil {
			return nil, "", err
		}
		var after string
		if page.Cursor != nil {
			after = *page.Cursor
		}
		return []k0rdent.ClusterRuntimeEventList{page}, after, nil
	})
}
