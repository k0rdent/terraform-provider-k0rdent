package behavior

import (
	"context"
	"errors"
	"iter"
	"math"
)

// OffsetPage is one decoded offset page together with the total the walker keeps
// across pages.
type OffsetPage[T any] struct {
	Items  []T
	Offset *int64
	Limit  int64
	Total  *int64
}

// Paging holds the request's paging parameters. The offset fields and the cursor
// fields are alternative styles that a single request should not mix.
type Paging struct {
	Offset    *int32
	Limit     *int32
	PageToken *string
	PageSize  *int
}

// Page is one decoded page, which may carry offset metadata, a continuation
// cursor, or neither.
type Page[T any] struct {
	Items     []T
	Offset    *int32
	Limit     *int32
	Total     *int64
	NextToken *string
}

// ValidCollection allows an omitted array on the terminal legacy cursor response.
func (p Page[T]) ValidCollection(allowLegacyEmpty bool) bool {
	return p.Items != nil || (allowLegacyEmpty && stringValue(p.NextToken) == "" &&
		p.Offset == nil && p.Limit == nil && p.Total == nil)
}

// PagingProblem describes a page that answered a different paging style than the
// request used, or that mixed the two. An empty string means the page fits the
// request.
func (p Page[T]) PagingProblem(request Paging, includeTotal *bool) string {
	offsetRequest := request.Offset != nil || request.Limit != nil || includeTotal != nil
	cursorRequest := request.PageToken != nil || request.PageSize != nil
	offsetReply := p.Offset != nil || p.Limit != nil || p.Total != nil
	cursorReply := stringValue(p.NextToken) != ""
	switch {
	case offsetRequest && cursorReply:
		return "response returned a continuation cursor for an offset request"
	case cursorRequest && offsetReply:
		return "response returned offset metadata for a cursor request"
	case offsetReply && cursorReply:
		return "response mixed offset and cursor metadata"
	default:
		return ""
	}
}

// RequiresCollection reports whether the request or the page itself promises
// items, which makes an omitted array a contract violation rather than an empty
// list.
func (p Page[T]) RequiresCollection(request Paging) bool {
	return int32Value(request.Offset) > 0 || stringValue(request.PageToken) != "" ||
		(p.Total != nil && *p.Total > 0) || stringValue(p.NextToken) != ""
}

// PageItems walks every page of a collection under the default page budget, using
// the paging style the request selected.
func PageItems[T any](ctx context.Context, paging Paging, fetch func(context.Context, Paging) (Page[T], error)) iter.Seq2[T, error] {
	return PageItemsWithBudget(ctx, paging, 0, fetch)
}

// PageItemsWithBudget uses the shared default when maxPages is not positive.
func PageItemsWithBudget[T any](ctx context.Context, paging Paging, maxPages int,
	fetch func(context.Context, Paging) (Page[T], error)) iter.Seq2[T, error] {
	if paging.PageToken != nil || paging.PageSize != nil {
		return CursorPageItemsWithBudget(ctx, paging, maxPages, fetch)
	}
	return offsetPageItems(ctx, paging, maxPages, fetch, nextOffset[T])
}

// PageItemsByLimit walks pages for an API that pages by limit, advancing on the
// reported total. With no offset, limit or includeTotal it walks cursors instead.
func PageItemsByLimit[T any](ctx context.Context, paging Paging, includeTotal *bool, fetch func(context.Context, Paging) (Page[T], error)) iter.Seq2[T, error] {
	if paging.Offset == nil && paging.Limit == nil && includeTotal == nil {
		return CursorPageItemsWithBudget(ctx, paging, 0, fetch)
	}
	return offsetPageItems(ctx, paging, 0, fetch, nextOffsetByLimit[T])
}

// CursorPageItemsWithBudget uses the shared default when maxPages is not positive.
func CursorPageItemsWithBudget[T any](ctx context.Context, paging Paging, maxPages int,
	fetch func(context.Context, Paging) (Page[T], error)) iter.Seq2[T, error] {
	start := stringValue(paging.PageToken)
	return CursorItemsWithBudget(ctx, start, maxPages, func(ctx context.Context, cursor string) ([]T, string, error) {
		params := paging
		if cursor != start || paging.PageToken != nil {
			params.PageToken = &cursor
		}
		page, err := fetch(ctx, params)
		if err == nil && (page.Offset != nil || page.Limit != nil || page.Total != nil) {
			err = errors.New("server returned offset metadata for a cursor request")
		}
		return page.Items, stringValue(page.NextToken), err
	})
}

func offsetPageItems[T any](ctx context.Context, paging Paging, maxPages int,
	fetch func(context.Context, Paging) (Page[T], error), advance func(OffsetPage[T], int64) (int64, bool, error)) iter.Seq2[T, error] {
	start := int64(int32Value(paging.Offset))
	return offsetItems(ctx, start, math.MaxInt32, maxPages, func(ctx context.Context, offset int64) (OffsetPage[T], error) {
		position, err := OffsetPageNumber(offset)
		if err != nil {
			return OffsetPage[T]{}, err
		}
		params := paging
		params.Offset = &position
		page, err := fetch(ctx, params)
		if err != nil {
			return OffsetPage[T]{}, err
		}
		if stringValue(page.NextToken) != "" {
			return OffsetPage[T]{}, errors.New("server returned a continuation cursor for an offset request")
		}
		if page.Limit != nil && *page.Limit <= 0 {
			return OffsetPage[T]{}, errors.New("server returned a nonpositive offset page limit")
		}
		if page.Offset == nil && page.Total == nil && page.Limit == nil && len(page.Items) > 0 {
			return OffsetPage[T]{}, errors.New("server returned no offset paging metadata")
		}
		result := OffsetPage[T]{Items: page.Items, Limit: int64(int32Value(page.Limit)), Total: page.Total}
		if page.Offset != nil {
			echo := int64(*page.Offset)
			result.Offset = &echo
		}
		if page.Limit == nil {
			result.Limit = int64(int32Value(params.Limit))
		}
		return result, nil
	}, advance)
}

func stringValue(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func int32Value(ptr *int32) int32 {
	if ptr == nil {
		return 0
	}
	return *ptr
}

func nextOffsetByLimit[T any](page OffsetPage[T], offset int64) (int64, bool, error) {
	if page.Total == nil || page.Limit <= 0 {
		return 0, false, errors.New("offset paging requires a reported total and a positive page limit")
	}
	remaining := max(0, *page.Total-offset)
	if int64(len(page.Items)) > min(page.Limit, remaining) {
		return 0, false, errors.New("page contains more items than its limit or the reported total allows")
	}
	if remaining <= page.Limit {
		return offset, false, nil
	}
	return offset + page.Limit, true, nil
}

// CursorItems walks pages by continuation cursor under the default page budget and
// yields an error if a page repeats a cursor.
func CursorItems[T any](ctx context.Context, start string, fetch func(context.Context, string) ([]T, string, error)) iter.Seq2[T, error] {
	return CursorItemsWithBudget(ctx, start, 0, fetch)
}

// CursorItemsWithBudget uses the shared default when maxPages is not positive.
func CursorItemsWithBudget[T any](ctx context.Context, start string, maxPages int,
	fetch func(context.Context, string) ([]T, string, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		seen := map[string]bool{start: true}
		items(ctx, start, maxPages, func(ctx context.Context, cursor string) ([]T, string, bool, error) {
			page, next, err := fetch(ctx, cursor)
			if err == nil && next != "" && seen[next] {
				err = errors.New("page repeated a continuation cursor")
			}
			seen[next] = true
			return page, next, next != "", err
		})(yield)
	}
}

// SinglePageItems yields the items of one call, for operations that never
// paginate.
func SinglePageItems[T any](ctx context.Context, fetch func(context.Context) ([]T, error)) iter.Seq2[T, error] {
	return items(ctx, struct{}{}, 1, func(ctx context.Context, position struct{}) ([]T, struct{}, bool, error) {
		page, err := fetch(ctx)
		return page, position, false, err
	})
}

// DefaultPageBudget bounds SDK collection walks without a caller-supplied limit.
const DefaultPageBudget = 1000

// PageBudgetForLocalLimit leaves room for the caller to return its own page
// limit error before the shared walker reaches its fallback budget.
func PageBudgetForLocalLimit(maxPages int) int {
	if maxPages > 0 && maxPages < math.MaxInt {
		return maxPages + 1
	}
	return maxPages
}

// ErrPageLimit is yielded when a walk reaches its page budget.
var ErrPageLimit = errors.New("pagination exceeded its page limit")

func items[T, Position any](ctx context.Context, start Position, maxPages int,
	fetch func(context.Context, Position) ([]T, Position, bool, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		position := start
		var zero T
		budget := max(0, maxPages)
		if budget == 0 {
			budget = DefaultPageBudget
		}
		for pages := 0; ; pages++ {
			if pages == budget {
				yield(zero, ErrPageLimit)
				return
			}
			if err := ctx.Err(); err != nil {
				yield(zero, err)
				return
			}
			page, next, more, err := fetch(ctx, position)
			if err == nil {
				err = ctx.Err()
			}
			if err != nil {
				yield(zero, err)
				return
			}
			if !yieldPage(ctx, page, yield) || !more {
				return
			}
			position = next
		}
	}
}

func yieldPage[T any](ctx context.Context, page []T, yield func(T, error) bool) bool {
	for _, item := range page {
		if err := ctx.Err(); err != nil {
			var zero T
			yield(zero, err)
			return false
		}
		if !yield(item, nil) {
			return false
		}
	}
	return true
}

// CollectItems drains an item sequence into a slice and returns the first error it
// meets. The slice is nil when the sequence yields nothing.
func CollectItems[T any](items iter.Seq2[T, error]) ([]T, error) {
	var all []T
	for item, err := range items {
		if err != nil {
			return nil, err
		}
		all = append(all, item)
	}
	return all, nil
}
