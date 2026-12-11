package filestore

import (
	"context"
	"errors"
	"iter"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// ErrPageLimit ends a walk at the caller's page limit, and errors.Is reports it.
var ErrPageLimit = errors.New("the file store list exceeded its page limit")

// AllFileStores walks the list with the caller's filters and yields every
// store. A maxPages of zero uses the shared default, and the walk ends with
// ErrPageLimit at the caller's limit.
func (c Client) AllFileStores(ctx context.Context, region, project string, params *k0rdent.ListFileStoresParams, edits ...k0rdent.RequestEditorFn) iter.Seq2[FileStore, error] {
	return Items(ctx, params, behavior.DefaultPageBudget, func(ctx context.Context, next *k0rdent.ListFileStoresParams) (Page, error) {
		return c.ListFileStores(ctx, region, project, next, edits...)
	})
}

// Items keeps the original filters. A zero page budget uses the shared default.
func Items(ctx context.Context, params *k0rdent.ListFileStoresParams, maxPages int,
	fetch func(context.Context, *k0rdent.ListFileStoresParams) (Page, error)) iter.Seq2[FileStore, error] {
	query := valueOr(params, k0rdent.ListFileStoresParams{})
	paging := pagingOf(query)
	walk := behavior.PageItemsWithBudget[FileStore]
	defaultCursor := query.Offset == nil && query.Limit == nil && query.IncludeTotal == nil
	cursor := defaultCursor || paging.PageToken != nil || paging.PageSize != nil
	if defaultCursor {
		walk = behavior.CursorPageItemsWithBudget[FileStore]
	}
	// Leave the final refusal to the local check so callers retain ErrPageLimit.
	sharedBudget := behavior.PageBudgetForLocalLimit(maxPages)
	return func(yield func(FileStore, error) bool) {
		pages := 0
		walk(ctx, paging, sharedBudget, func(ctx context.Context, position behavior.Paging) (behavior.Page[FileStore], error) {
			if maxPages > 0 && pages == maxPages {
				return behavior.Page[FileStore]{}, ErrPageLimit
			}
			pages++
			next := query
			next.Offset, next.PageToken = position.Offset, position.PageToken
			page, err := fetch(ctx, &next)
			return page.pagingPage(cursor), err
		})(yield)
	}
}

func pagingOf(query k0rdent.ListFileStoresParams) behavior.Paging {
	return behavior.Paging{Offset: query.Offset, Limit: query.Limit, PageToken: query.PageToken, PageSize: query.PageSize}
}

func (p Page) pagingPage(cursor bool) behavior.Page[FileStore] {
	items := valueOr(p.FileStores, nil)
	total := p.TotalCount
	// Older servers can put the count in a complete cursor reply without an
	// offset, a limit, or a continuation. Keep the reported total on Page.
	if cursor && p.Offset == nil && p.Limit == nil && valueOr(p.NextPageToken, "") == "" &&
		total != nil && *total == int64(len(items)) {
		total = nil
	}
	return behavior.Page[FileStore]{Items: items, Offset: p.Offset, Limit: p.Limit, Total: total, NextToken: p.NextPageToken}
}
