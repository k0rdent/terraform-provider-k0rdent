package behavior

import (
	"context"
	"fmt"
	"iter"
)

// CursorItemsWithTotalAndBudget uses the shared default when maxPages is not positive.
func CursorItemsWithTotalAndBudget[T any](ctx context.Context, start string, maxPages int,
	fetch func(context.Context, string) (Page[T], error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var visited int64
		var total *int64
		CursorItemsWithBudget(ctx, start, maxPages, func(ctx context.Context, cursor string) ([]T, string, error) {
			page, err := fetch(ctx, cursor)
			next := stringValue(page.NextToken)
			if err != nil || start != "" {
				return page.Items, next, err
			}
			total, err = retainPageTotal(total, page.Total)
			if err != nil {
				return nil, "", err
			}
			visited += int64(len(page.Items))
			if total != nil {
				switch {
				case visited > *total:
					return nil, "", fmt.Errorf("page extends beyond the reported total of %d", *total)
				case next == "" && visited < *total:
					return nil, "", fmt.Errorf("list ended after %d items, before the reported total of %d", visited, *total)
				}
			}
			return page.Items, next, nil
		})(yield)
	}
}
