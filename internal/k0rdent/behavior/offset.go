package behavior

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
)

// OffsetPageNumber converts an offset or page size into the API's 32-bit range,
// rejecting negative values and values above math.MaxInt32.
func OffsetPageNumber(value int64) (int32, error) {
	if value < 0 || value > math.MaxInt32 {
		return 0, fmt.Errorf("page value %d is outside the supported range", value)
	}
	return int32(value), nil
}

// OffsetItemsWithBudget uses the shared default when maxPages is not positive.
func OffsetItemsWithBudget[T any](ctx context.Context, start, maxOffset int64, maxPages int,
	fetch func(context.Context, int64) (OffsetPage[T], error)) iter.Seq2[T, error] {
	return offsetItems(ctx, start, maxOffset, maxPages, fetch, nextOffset[T])
}

func offsetItems[T any](ctx context.Context, start, maxOffset int64, maxPages int,
	fetch func(context.Context, int64) (OffsetPage[T], error), advance func(OffsetPage[T], int64) (int64, bool, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var total *int64
		items(ctx, start, maxPages, func(ctx context.Context, offset int64) ([]T, int64, bool, error) {
			if offset < 0 || offset > maxOffset {
				return nil, 0, false, fmt.Errorf("page offset %d outside the supported range", offset)
			}
			page, err := fetch(ctx, offset)
			if err != nil {
				return nil, 0, false, err
			}
			total, err = retainPageTotal(total, page.Total)
			if err != nil {
				return nil, 0, false, err
			}
			page.Total = total
			if page.Offset != nil && *page.Offset != offset {
				return nil, 0, false, fmt.Errorf("page returned offset %d for requested offset %d", *page.Offset, offset)
			}
			next, more, err := advance(page, offset)
			return page.Items, next, more, err
		})(yield)
	}
}

// nextOffset advances by item count and stops on an empty page even if the total disagrees.
// A short page without a known limit could have a continuation.
func nextOffset[T any](page OffsetPage[T], offset int64) (int64, bool, error) {
	count := int64(len(page.Items))
	if count == 0 {
		return offset, false, nil
	}
	if count > math.MaxInt64-offset {
		return 0, false, errors.New("next page offset overflows int64")
	}
	next := offset + count
	if page.Total != nil {
		if next > *page.Total {
			return 0, false, fmt.Errorf("page extends beyond the reported total of %d", *page.Total)
		}
		return next, next < *page.Total, nil
	}
	return next, page.Limit <= 0 || count >= page.Limit, nil
}

func retainPageTotal(previous, reported *int64) (*int64, error) {
	if reported == nil {
		return previous, nil
	}
	if *reported < 0 {
		return nil, fmt.Errorf("page reported a negative total of %d", *reported)
	}
	if previous == nil {
		return new(*reported), nil
	}
	if *previous != *reported {
		return nil, fmt.Errorf("the reported total changed from %d to %d during pagination", *previous, *reported)
	}
	return previous, nil
}

// ErrOffsetPageLimit reports a catalog walk that reached its page budget before
// the catalog ended.
var ErrOffsetPageLimit = errors.New("offset catalog reached its page limit")

// ReadOffsetPages reads a catalog by offset until it ends, stops short of size,
// or reaches the reported total. A full page without a total at the page limit
// allows one extra fetch to check for an empty page. An exhausted page budget
// returns ErrOffsetPageLimit. The size must be positive and fit in 32 bits.
func ReadOffsetPages[T any](size, maxPages int, fetch func(offset, limit int32) (OffsetPage[T], error)) ([]T, error) {
	limit, err := OffsetPageNumber(int64(size))
	if err != nil || limit == 0 {
		return nil, fmt.Errorf("page size %d is outside the supported range", size)
	}
	var rows []T
	probe := false
	for pages := 0; pages < maxPages || probe; pages++ {
		offset, err := OffsetPageNumber(int64(len(rows)))
		if err != nil {
			return nil, err
		}
		page, err := fetch(offset, limit)
		if err != nil {
			return nil, err
		}
		switch {
		case len(page.Items) == 0:
			return rows, nil
		case pages == maxPages:
			return nil, ErrOffsetPageLimit
		}
		rows = append(rows, page.Items...)
		switch {
		case page.Total == nil && len(page.Items) < size:
			return rows, nil
		case page.Total != nil && int64(len(rows)) >= *page.Total:
			return rows, nil
		}
		probe = page.Total == nil && len(page.Items) == size
	}
	return nil, ErrOffsetPageLimit
}

// ReadStableOffsetPages retries a walk if totals change or outnumber the unique rows.
func ReadStableOffsetPages[T any](size, maxPages, attempts int, key func(T) string, fetch func(offset, limit int32) (OffsetPage[T], error)) (rows []T, stable bool, err error) {
	if attempts <= 0 {
		return nil, false, fmt.Errorf("catalog attempts %d must be positive", attempts)
	}
	for range attempts {
		var (
			total *int64
			moved bool
		)
		items, err := ReadOffsetPages(size, maxPages, func(offset, limit int32) (OffsetPage[T], error) {
			page, err := fetch(offset, limit)
			if page.Total != nil {
				moved = moved || (total != nil && *total != *page.Total)
				total = page.Total
			}
			return page, err
		})
		if err != nil {
			return nil, false, err
		}
		rows = FirstOfEach(items, key)
		if total == nil || (!moved && int64(len(rows)) >= *total) {
			return rows, true, nil
		}
	}
	return rows, false, nil
}

// FirstOfEach keeps the first item for each key, in the original order. An empty
// key never deduplicates, and the result does not alias the input slice.
func FirstOfEach[T any](items []T, key func(T) string) []T {
	seen := make(map[string]bool, len(items))
	out := items[:0:0]
	for _, item := range items {
		k := key(item)
		if k != "" && seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, item)
	}
	return out
}
