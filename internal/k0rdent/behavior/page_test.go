package behavior_test

import (
	"context"
	"errors"
	"iter"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

func TestOffsetPageNumberChecksTheWireRange(t *testing.T) {
	for _, value := range []int64{0, math.MaxInt32} {
		got, err := behavior.OffsetPageNumber(value)
		if err != nil || int64(got) != value {
			t.Errorf("page value %d became %d, %v", value, got, err)
		}
	}
	for _, value := range []int64{-1, math.MaxInt32 + 1} {
		if got, err := behavior.OffsetPageNumber(value); err == nil {
			t.Errorf("out-of-range page value %d became %d without an error", value, got)
		}
	}
}

func TestOffsetItemsRejectsBadProgress(t *testing.T) {
	for _, test := range []struct {
		name       string
		start      int64
		limit      int64
		firstPage  behavior.OffsetPage[string]
		wantCalls  int
		wantValues []string
		wantError  string
	}{
		{name: "negative start", start: -1, limit: math.MaxInt32, wantError: "outside the supported range"},
		{name: "beyond limit", start: math.MaxInt32 + 1, limit: math.MaxInt32, wantError: "outside the supported range"},
		{
			name: "offset exactly at limit", start: math.MaxInt32, limit: math.MaxInt32,
			firstPage: behavior.OffsetPage[string]{Items: []string{"last"}, Limit: 1}, wantCalls: 1,
			wantValues: []string{"last"}, wantError: "outside the supported range",
		},
		{
			name: "echoed offset differs", start: 3, limit: math.MaxInt32,
			firstPage: behavior.OffsetPage[string]{Offset: new(int64(2)), Items: []string{"last"}}, wantCalls: 1,
			wantError: "requested offset 3",
		},
		{
			name: "empty page before total", start: 3, limit: math.MaxInt32,
			firstPage: behavior.OffsetPage[string]{Total: new(int64(4))}, wantCalls: 1,
		},
		{
			name: "cannot represent next offset", start: math.MaxInt64, limit: math.MaxInt64,
			firstPage: behavior.OffsetPage[string]{Items: []string{"overflow"}}, wantCalls: 1,
			wantError: "overflows int64",
		},
		{
			name: "empty page at total", start: math.MaxInt64, limit: math.MaxInt64,
			firstPage: behavior.OffsetPage[string]{Total: new(int64(math.MaxInt64))}, wantCalls: 1,
		},
		{
			name: "empty page beyond total", start: 5, limit: math.MaxInt32,
			firstPage: behavior.OffsetPage[string]{Total: new(int64(3))}, wantCalls: 1,
		},
		{
			name: "negative reported total", start: 0, limit: math.MaxInt32,
			firstPage: behavior.OffsetPage[string]{Total: new(int64(-1))}, wantCalls: 1,
			wantError: "negative total",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls int
			items := behavior.OffsetItemsWithBudget(t.Context(), test.start, test.limit, 0, func(_ context.Context, offset int64) (behavior.OffsetPage[string], error) {
				calls++
				if calls > test.wantCalls || offset != test.start {
					t.Fatalf("unexpected fetch at offset %d", offset)
				}
				return test.firstPage, nil
			})
			got, failures := visitPages(items)
			if calls != test.wantCalls || !slices.Equal(got, test.wantValues) {
				t.Fatalf("visited %v in %d calls, want %v in %d", got, calls, test.wantValues, test.wantCalls)
			}
			assertPageFailure(t, failures, test.wantError)
		})
	}
}

func TestOffsetItemsContinuesWithoutTotalOrLimit(t *testing.T) {
	var offsets []int64
	items := behavior.OffsetItemsWithBudget(t.Context(), 0, math.MaxInt32, 0, func(_ context.Context, offset int64) (behavior.OffsetPage[string], error) {
		offsets = append(offsets, offset)
		switch offset {
		case 0:
			return behavior.OffsetPage[string]{Items: []string{"first", "second"}}, nil
		case 2:
			return behavior.OffsetPage[string]{Items: []string{"third"}}, nil
		case 3:
			return behavior.OffsetPage[string]{}, nil
		default:
			t.Fatalf("unexpected fetch at offset %d", offset)
			return behavior.OffsetPage[string]{}, nil
		}
	})
	got, failures := visitPages(items)
	assertPageFailure(t, failures, "")
	if !slices.Equal(offsets, []int64{0, 2, 3}) || !slices.Equal(got, []string{"first", "second", "third"}) {
		t.Fatalf("offsets %v gave %v", offsets, got)
	}
}

func TestOffsetWalksStopOnAnEmptyPageBeforeTotal(t *testing.T) {
	want := []string{"first", "second"}
	fetch := func(t *testing.T, offset int64) (behavior.OffsetPage[string], error) {
		t.Helper()
		switch offset {
		case 0:
			return behavior.OffsetPage[string]{Items: []string{"first", "second"}, Limit: 2, Total: new(int64(3))}, nil
		case 2:
			return behavior.OffsetPage[string]{Total: new(int64(3))}, nil
		default:
			t.Fatalf("unexpected fetch at offset %d", offset)
			return behavior.OffsetPage[string]{}, nil
		}
	}
	t.Run("iterator", func(t *testing.T) {
		items := behavior.OffsetItemsWithBudget(t.Context(), 0, math.MaxInt32, 3, func(_ context.Context, offset int64) (behavior.OffsetPage[string], error) {
			return fetch(t, offset)
		})
		got, err := behavior.CollectItems(items)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("collected %v, %v, want %v without error", got, err, want)
		}
	})
	t.Run("catalog", func(t *testing.T) {
		got, err := behavior.ReadOffsetPages(2, 3, func(offset, limit int32) (behavior.OffsetPage[string], error) {
			if limit != 2 {
				t.Fatalf("requested limit %d, want 2", limit)
			}
			return fetch(t, int64(offset))
		})
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("read %v, %v, want %v without error", got, err, want)
		}
	})
}

func TestOffsetItemsRetainsTheFirstReportedTotalWithinEachWalk(t *testing.T) {
	var offsets []int64
	reported := int64(3)
	walk := behavior.OffsetItemsWithBudget(t.Context(), 0, math.MaxInt32, 0, func(_ context.Context, offset int64) (behavior.OffsetPage[string], error) {
		offsets = append(offsets, offset)
		switch offset {
		case 0:
			return behavior.OffsetPage[string]{Items: []string{"first"}, Limit: 1, Total: &reported}, nil
		case 1:
			return behavior.OffsetPage[string]{Items: []string{"second"}, Limit: 2}, nil
		case 2:
			return behavior.OffsetPage[string]{Items: []string{"third"}, Limit: 2}, nil
		default:
			t.Fatalf("unexpected fetch at offset %d", offset)
			return behavior.OffsetPage[string]{}, nil
		}
	})
	got, failures := visitPages(walk)
	assertPageFailure(t, failures, "")
	if !slices.Equal(offsets, []int64{0, 1, 2}) || !slices.Equal(got, []string{"first", "second", "third"}) {
		t.Fatalf("offsets %v gave %v", offsets, got)
	}

	offsets = nil
	reported = 1
	got, failures = visitPages(walk)
	assertPageFailure(t, failures, "")
	if !slices.Equal(offsets, []int64{0}) || !slices.Equal(got, []string{"first"}) {
		t.Fatalf("second walk: offsets %v gave %v", offsets, got)
	}
}

func TestPageItemsUsesRequestedLimitIfServerOmitsIt(t *testing.T) {
	params := behavior.Paging{Offset: new(int32(3)), Limit: new(int32(2))}
	var calls int
	items := behavior.PageItems(t.Context(), params, func(_ context.Context, request behavior.Paging) (behavior.Page[string], error) {
		calls++
		if calls != 1 || *request.Offset != 3 || *request.Limit != 2 {
			t.Fatal("unexpected page request", request)
		}
		return behavior.Page[string]{Items: []string{"last"}, Offset: new(int32(3))}, nil
	})
	got, failures := visitPages(items)
	assertPageFailure(t, failures, "")
	if calls != 1 || !slices.Equal(got, []string{"last"}) || *params.Offset != 3 {
		t.Fatalf("offset = %d, items = %v, calls = %d", *params.Offset, got, calls)
	}
}

func TestPageItemsRejectsNonpositiveResponseLimits(t *testing.T) {
	for _, limit := range []int32{0, -1} {
		calls := 0
		items := behavior.PageItems(t.Context(), behavior.Paging{}, func(context.Context, behavior.Paging) (behavior.Page[string], error) {
			calls++
			if calls != 1 {
				t.Fatalf("fetched another page after a reported limit of %d", limit)
			}
			return behavior.Page[string]{Items: []string{"invalid"}, Limit: &limit}, nil
		})
		got, failures := visitPages(items)
		assertPageFailure(t, failures, "nonpositive offset page limit")
		if calls != 1 || len(got) != 0 {
			t.Fatalf("page with limit %d yielded %v after %d calls", limit, got, calls)
		}
	}
}

func TestPageItemsChecksPagesWithoutPagingMetadata(t *testing.T) {
	for _, test := range []struct {
		name, wantError string
		rows            []string
	}{
		{name: "empty final page", rows: []string{}},
		{name: "unverified rows", wantError: "no offset paging metadata", rows: []string{"partial"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			items := behavior.PageItems(t.Context(), behavior.Paging{}, func(_ context.Context, request behavior.Paging) (behavior.Page[string], error) {
				calls++
				if calls != 1 || request.Offset == nil || *request.Offset != 0 {
					t.Fatalf("unexpected fetch after a page without paging metadata: %+v", request)
				}
				return behavior.Page[string]{Items: test.rows}, nil
			})
			got, failures := visitPages(items)
			if calls != 1 || len(got) != 0 {
				t.Fatalf("yielded %v after %d fetches, want no items after one fetch", got, calls)
			}
			assertPageFailure(t, failures, test.wantError)
		})
	}
}

func TestCursorItemsRejectsRepeatedCursors(t *testing.T) {
	for _, repeated := range []string{"start", "next"} {
		t.Run(repeated, func(t *testing.T) {
			var cursors []string
			items := behavior.CursorItems(t.Context(), "start", func(_ context.Context, cursor string) ([]string, string, error) {
				cursors = append(cursors, cursor)
				if len(cursors) == 1 && cursor == "start" {
					return []string{"first"}, "next", nil
				}
				if len(cursors) == 2 && cursor == "next" {
					return []string{"untrusted"}, repeated, nil
				}
				t.Fatalf("unexpected fetch at cursor %q after %v", cursor, cursors)
				return nil, "", nil
			})
			got, failures := visitPages(items)
			if !slices.Equal(cursors, []string{"start", "next"}) || !slices.Equal(got, []string{"first"}) {
				t.Fatalf("requests %v yielded %v", cursors, got)
			}
			assertPageFailure(t, failures, "repeated a continuation cursor")
		})
	}
}

func TestCursorPageItemsIgnoresOffsetMetadata(t *testing.T) {
	paging := behavior.Paging{PageToken: new("start"), PageSize: new(1)}
	var cursors []string
	items := behavior.PageItems(t.Context(), paging, func(_ context.Context, request behavior.Paging) (behavior.Page[string], error) {
		cursor := *request.PageToken
		cursors = append(cursors, cursor)
		switch cursor {
		case "start":
			return behavior.Page[string]{Items: []string{"first"}, Offset: new(int32(20)), Limit: new(int32(1)), Total: new(int64(21)), NextToken: new("next")}, nil
		case "next":
			return behavior.Page[string]{Items: []string{"last"}, Offset: new(int32(0)), Limit: new(int32(1)), Total: new(int64(3))}, nil
		default:
			t.Fatalf("unexpected cursor %q", cursor)
			return behavior.Page[string]{}, nil
		}
	})
	got, failures := visitPages(items)
	if !slices.Equal(cursors, []string{"start", "next"}) || !slices.Equal(got, []string{"first", "last"}) || len(failures) != 0 {
		t.Fatalf("requests %v yielded %v and %v", cursors, got, failures)
	}
}

func TestOffsetItemsObservesCancellationBetweenItems(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	items := behavior.OffsetItemsWithBudget(ctx, 0, math.MaxInt32, 0, func(context.Context, int64) (behavior.OffsetPage[string], error) {
		return behavior.OffsetPage[string]{Items: []string{"first", "second"}, Total: new(int64(2))}, nil
	})
	var got []string
	var failures []error
	for item, err := range items {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		got = append(got, item)
		cancel()
	}
	if !slices.Equal(got, []string{"first"}) || len(failures) != 1 || !errors.Is(failures[0], context.Canceled) {
		t.Fatalf("visited %v and returned errors %v", got, failures)
	}
}

func TestIteratorReportsCancellationDuringAnEmptyFinalPage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	items := behavior.SinglePageItems(ctx, func(context.Context) ([]string, error) {
		cancel()
		return nil, nil
	})
	got, failures := visitPages(items)
	if len(got) != 0 || len(failures) != 1 || !errors.Is(failures[0], context.Canceled) {
		t.Fatalf("visited %v and returned errors %v", got, failures)
	}
}

func TestPageIteratorsFetchOnlyWhenTheNextItemNeedsAPage(t *testing.T) {
	for _, factory := range pageIteratorFactories() {
		t.Run(factory.name, func(t *testing.T) {
			requests := 0
			sequence := factory.newWalk(t.Context(), &requests, 0, nil)
			if requests != 0 {
				t.Fatalf("creating the iterator made %d requests", requests)
			}
			var got []string
			for item, err := range sequence {
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, item)
				wantRequests := (len(got) + 1) / 2
				if requests != wantRequests {
					t.Fatalf("%d items caused %d requests, want %d", len(got), requests, wantRequests)
				}
			}
			if !slices.Equal(got, []string{"first", "second", "third", "fourth"}) || requests != 2 {
				t.Fatalf("walk yielded %v after %d requests", got, requests)
			}

			requests = 0
			for _, err := range factory.newWalk(t.Context(), &requests, 0, nil) {
				if err != nil {
					t.Fatal(err)
				}
				break
			}
			if requests != 1 {
				t.Fatalf("breaking after one item left %d requests, want 1", requests)
			}
		})
	}
}

func TestPageIteratorsStopAtTheirBudgetWithOneError(t *testing.T) {
	for _, factory := range pageIteratorFactories() {
		t.Run(factory.name, func(t *testing.T) {
			requests := 0
			got, failures := visitPages(factory.newWalk(t.Context(), &requests, 1, nil))
			if !slices.Equal(got, []string{"first", "second"}) || requests != 1 || len(failures) != 1 || !errors.Is(failures[0], behavior.ErrPageLimit) {
				t.Fatalf("walk yielded %v and %v after %d requests", got, failures, requests)
			}
		})
	}
}

func TestPageIteratorsYieldAFailedPageOnce(t *testing.T) {
	pageFailure := errors.New("page failed")
	for _, factory := range pageIteratorFactories() {
		t.Run(factory.name, func(t *testing.T) {
			requests := 0
			got, failures := visitPages(factory.newWalk(t.Context(), &requests, 0, pageFailure))
			if !slices.Equal(got, []string{"first", "second"}) || requests != 2 || len(failures) != 1 || !errors.Is(failures[0], pageFailure) {
				t.Fatalf("walk yielded %v and %v after %d requests", got, failures, requests)
			}
		})
	}
}

type pageIteratorFactory struct {
	name    string
	newWalk func(context.Context, *int, int, error) iter.Seq2[string, error]
}

func pageIteratorFactories() []pageIteratorFactory {
	return []pageIteratorFactory{
		{
			name: "cursor",
			newWalk: func(ctx context.Context, requests *int, budget int, failure error) iter.Seq2[string, error] {
				return behavior.CursorItemsWithBudget(ctx, "start", budget, func(context.Context, string) ([]string, string, error) {
					*requests++
					switch *requests {
					case 1:
						return []string{"first", "second"}, "next", nil
					case 2:
						if failure != nil {
							return nil, "", failure
						}
						return []string{"third", "fourth"}, "", nil
					default:
						return nil, "", errors.New("unexpected page request")
					}
				})
			},
		},
		{
			name: "offset",
			newWalk: func(ctx context.Context, requests *int, budget int, failure error) iter.Seq2[string, error] {
				return behavior.OffsetItemsWithBudget(ctx, 0, math.MaxInt32, budget, func(_ context.Context, offset int64) (behavior.OffsetPage[string], error) {
					*requests++
					if *requests == 2 && failure != nil {
						return behavior.OffsetPage[string]{}, failure
					}
					if *requests > 2 {
						return behavior.OffsetPage[string]{}, errors.New("unexpected page request")
					}
					return behavior.OffsetPage[string]{
						Items:  []string{[]string{"first", "third"}[*requests-1], []string{"second", "fourth"}[*requests-1]},
						Offset: new(offset), Limit: 2, Total: new(int64(4)),
					}, nil
				})
			},
		},
	}
}

func visitPages(items iter.Seq2[string, error]) ([]string, []error) {
	var values []string
	var failures []error
	for value, err := range items {
		if err != nil {
			failures = append(failures, err)
		} else {
			values = append(values, value)
		}
	}
	return values, failures
}

func assertPageFailure(t *testing.T, failures []error, want string) {
	t.Helper()
	if want == "" {
		if len(failures) > 0 {
			t.Fatalf("unexpected page errors %v", failures)
		}
		return
	}
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), want) {
		t.Fatalf("page errors = %v, want one matching %q", failures, want)
	}
}
