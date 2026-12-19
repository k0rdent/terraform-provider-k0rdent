package provider

import (
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// A small pager so a test can fill a page and hit the bound by hand.
var testPager = pager{size: 2, maxPages: 3}

func tokenOf(s string) *string { return &s }

func TestOffsetPageValuesStayInTheAPIIntegerRange(t *testing.T) {
	t.Parallel()
	for _, value := range []int64{0, math.MaxInt32} {
		got, err := offsetPageNumber(value)
		if err != nil || int64(got) != value {
			t.Errorf("page value %d returned %d, %v", value, got, err)
		}
	}
	for _, value := range []int64{-1, int64(math.MaxInt32) + 1} {
		if got, err := offsetPageNumber(value); err == nil {
			t.Errorf("out-of-range page value %d returned %d without an error", value, got)
		}
	}
}

func TestTokenPagingReadsEveryPage(t *testing.T) {
	pages := map[string]page[string]{
		"":   {items: []string{"a", "b"}, next: tokenOf("p2")},
		"p2": {next: tokenOf("p3")}, // an empty page with a token is not the end
		"p3": {items: []string{"c"}, next: tokenOf("")},
	}
	var asked []string
	got, err := byToken(testPager, "networks", func(token *string, size *int) (page[string], error) {
		if *size != testPager.size {
			t.Errorf("asked for %d rows, want %d", *size, testPager.size)
		}
		asked = append(asked, deref(token))
		return pages[deref(token)], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("got %v, want every page in order", got)
	}
	if !slices.Equal(asked, []string{"", "p2", "p3"}) {
		t.Errorf("asked for %v, want each token once", asked)
	}
}

func TestOffsetPagingStopsWhereTheTotalSays(t *testing.T) {
	total := int64(3)
	var offsets []int32
	got, err := byOffset(testPager, "projects", func(offset, limit int32) (page[int32], error) {
		if limit != int32(testPager.size) {
			t.Errorf("limit %d, want %d", limit, testPager.size)
		}
		offsets = append(offsets, offset)
		rows := []int32{offset, offset + 1}[:min(2, 3-offset)]
		return page[int32]{items: rows, total: &total}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !slices.Equal(offsets, []int32{0, 2}) {
		t.Errorf("got %v from offsets %v, want 3 rows from 0 and 2", got, offsets)
	}
}

func TestOffsetCatalogRowBudget(t *testing.T) {
	p := pager{size: 3, maxPages: 4, maxRows: 4}
	for _, tc := range []struct {
		name  string
		total int64
	}{
		{name: "complete at the budget", total: 4},
		{name: "last page exceeds the budget", total: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []string{"a", "b", "c", "d", "e"}[:tc.total]
			got, err := readByOffsetAt(p, "projects", func(row string) string { return row },
				func(offset, limit int32) (page[string], error) {
					end := min(int64(offset+limit), tc.total)
					return page[string]{items: rows[offset:end], total: &tc.total}, nil
				})
			if tc.total == int64(p.maxRows) {
				if err != nil || !slices.Equal(got, rows) {
					t.Fatalf("complete list at the budget returned %v, %v", got, err)
				}
				return
			}
			var bound errListDidNotEnd
			if got != nil || !errors.As(err, &bound) || bound.maxRows != p.maxRows {
				t.Fatalf("list beyond the budget returned %v, %v, want a row limit error and no rows", got, err)
			}
		})
	}
}

func TestProjectCatalogOneRowPagesReportTheRowBudget(t *testing.T) {
	t.Parallel()
	total := int64(maxCatalogRows + 1)
	calls := 0
	var diags diag.Diagnostics
	got, ok := listByOffsetAt(&diags, projectCatalogPager(), "projects",
		func(row int32) string { return strconv.Itoa(int(row)) },
		func(offset, _ int32) (page[int32], error) {
			calls++
			return page[int32]{items: []int32{offset}, total: &total}, nil
		})
	if calls != maxCatalogRows {
		t.Errorf("made %d requests, want %d and no probe when the total exceeds the budget", calls, maxCatalogRows)
	}
	if ok || got != nil || !diags.HasError() {
		t.Fatalf("read %d projects with %v, want a row budget error and no projects", len(got), diags)
	}
	if detail := diags.Errors()[0].Detail(); !strings.Contains(detail, "after 20000 rows") {
		t.Errorf("diagnostic = %q, want it to name the row budget", detail)
	}
}

// Without `totalCount` a full page says nothing, and only a short one ends the
// list. Stopping at the first full page was the bug in the project list.
func TestOffsetPagingWithoutATotalReadsUntilAShortPage(t *testing.T) {
	calls := 0
	got, err := byOffset(testPager, "projects", func(offset, _ int32) (page[int32], error) {
		calls++
		if offset >= 4 {
			return page[int32]{items: []int32{offset}}, nil
		}
		return page[int32]{items: []int32{offset, offset + 1}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || calls != 3 {
		t.Errorf("got %d rows in %d calls, want 5 in 3", len(got), calls)
	}
}

// A total the rows never reach would otherwise spin until the bound.
func TestOffsetPagingStopsOnAnEmptyPageWhateverTheTotal(t *testing.T) {
	total := int64(100)
	calls := 0
	got, err := byOffset(testPager, "projects", func(offset, _ int32) (page[int32], error) {
		calls++
		if offset > 0 {
			return page[int32]{total: &total}, nil
		}
		return page[int32]{items: []int32{0, 1}, total: &total}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || calls != 2 {
		t.Errorf("got %d rows in %d calls, want 2 in 2", len(got), calls)
	}
}

// A list that never ends returns nothing, rather than the part it read, and
// the error names the list.
func TestPagingStopsAtTheBound(t *testing.T) {
	calls := 0
	got, err := byToken(testPager, "VPC peerings", func(*string, *int) (page[string], error) {
		calls++
		return page[string]{items: []string{"x"}, next: tokenOf("same")}, nil
	})
	if got != nil || err == nil || calls != testPager.maxPages {
		t.Fatalf("got %v, %v after %d calls, want nothing and an error after %d", got, err, calls, testPager.maxPages)
	}

	_, err = byOffset(testPager, "projects", func(int32, int32) (page[int32], error) {
		return page[int32]{items: []int32{1, 2}}, nil
	})
	if err == nil {
		t.Fatal("a list of full pages with no total ended")
	}

	var diags diag.Diagnostics
	addListError(&diags, "VPC peerings", errListDidNotEnd{noun: "VPC peerings", maxPages: testPager.maxPages})
	if s := diags.Errors()[0].Summary(); s != "The list of VPC peerings did not end" {
		t.Errorf("summary %q does not name the list", s)
	}
}

// A failure on a later page drops the pages before it, and reaches the
// diagnostic the same way a failure on the first page would.
func TestPagingStopsOnAFailedPage(t *testing.T) {
	cases := map[string]struct {
		err     error
		summary string
		detail  string
	}{
		"transport": {
			err: errors.New("connection reset"), summary: "Could not list the subnets",
			detail: "The request did not complete: connection reset",
		},
		"unreadable": {
			err: unreadPage(&http.Response{StatusCode: 500, Status: "500 Internal Server Error"},
				[]byte(`{"error":{"code":500,"message":"boom","requestId":"req-9"}}`)),
			summary: "Could not list the subnets", detail: "req-9",
		},
		"caller's own": {
			err:     refusePage("No such network", `No network named "n" in project "p".`),
			summary: "No such network", detail: `No network named "n"`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := byToken(testPager, "subnets", func(token *string, _ *int) (page[string], error) {
				if token == nil {
					return page[string]{items: []string{"a"}, next: tokenOf("p2")}, nil
				}
				return page[string]{}, tc.err
			})
			if got != nil || err == nil {
				t.Fatalf("got %v, %v, want nothing and the error", got, err)
			}
			var diags diag.Diagnostics
			addListError(&diags, "subnets", err)
			e := diags.Errors()
			if len(e) != 1 || e[0].Summary() != tc.summary || !strings.Contains(e[0].Detail(), tc.detail) {
				t.Errorf("got %v, want %q containing %q", e, tc.summary, tc.detail)
			}
		})
	}
}

// A row read twice is kept once, in the place it was first read, and `offset`
// still advances by every row received. A row without a key is never dropped,
// so a caller that can't read one still reports it its own way.
func TestOffsetListingDropsARowReadTwice(t *testing.T) {
	total := int64(4)
	var offsets []int32
	var diags diag.Diagnostics
	got, ok := listByOffset(&diags, "security groups", func(s string) string { return strings.TrimPrefix(s, "?") },
		func(offset, _ int32) (page[string], error) {
			offsets = append(offsets, offset)
			if offset == 0 {
				return page[string]{items: []string{"b", "a"}, total: &total}, nil
			}
			return page[string]{items: []string{"a", "c", "?", "?"}, total: &total}, nil
		})
	if !ok {
		t.Fatal(diags)
	}
	if want := []string{"b", "a", "c", "?", "?"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if !slices.Equal(offsets, []int32{0, 2}) {
		t.Errorf("offsets %v, want 0 then 2", offsets)
	}
}

// A smaller page must not lower the number of rows a list may hold. The
// acceptance suite asks for two rows a page, and the fake serves 501 address
// pools, which is far past 40 pages of two.
func TestASmallOffsetPageStillReadsALongList(t *testing.T) {
	was := OffsetPageLimit
	OffsetPageLimit = 2
	t.Cleanup(func() { OffsetPageLimit = was })
	total := int64(501)
	var diags diag.Diagnostics
	got, ok := listByOffset(&diags, "address pools", func(n int32) string { return strconv.Itoa(int(n)) },
		func(offset, limit int32) (page[int32], error) {
			var items []int32
			for n := offset; n < offset+limit && int64(n) < total; n++ {
				items = append(items, n)
			}
			return page[int32]{items: items, total: &total}, nil
		})
	if !ok {
		t.Fatal(diags)
	}
	if len(got) != int(total) {
		t.Errorf("read %d rows, want %d", len(got), total)
	}
}

// shiftingList serves rows by position, as the offset contract does, and
// applies change once, after the first page of the first walk is served.
type shiftingList struct {
	rows    []string
	change  func([]string) []string
	offsets []int32
}

func (l *shiftingList) page(offset, limit int32) (page[string], error) {
	l.offsets = append(l.offsets, offset)
	start := min(int(offset), len(l.rows))
	got := slices.Clone(l.rows[start:min(start+int(limit), len(l.rows))])
	total := int64(len(l.rows))
	if l.change != nil {
		l.rows, l.change = l.change(l.rows), nil
	}
	return page[string]{items: got, total: &total}, nil
}

func withOffsetLimit(t *testing.T, limit int) {
	t.Helper()
	was := OffsetPageLimit
	OffsetPageLimit = limit
	t.Cleanup(func() { OffsetPageLimit = was })
}

func identity(s string) string { return s }

// A row deleted from a page already read pulls an unread one back onto it, so
// the first walk skips c and keeps the deleted b, and its count still matches.
// The count moved between pages, so the list is read again from 0, and the
// re-read has c and not b.
func TestOffsetListingRereadsARowSkippedByADelete(t *testing.T) {
	withOffsetLimit(t, 2)
	l := &shiftingList{rows: []string{"a", "b", "c", "d", "e"},
		change: func(rows []string) []string { return slices.Delete(rows, 1, 2) }}
	var diags diag.Diagnostics
	got, ok := listByOffset(&diags, "networks", identity, l.page)
	if !ok || diags.HasError() {
		t.Fatal(diags)
	}
	if diags.WarningsCount() != 0 {
		t.Errorf("warned %v, want the re-read to settle", diags.Warnings())
	}
	if want := []string{"a", "c", "d", "e"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if want := []int32{0, 2, 0, 2}; !slices.Equal(l.offsets, want) {
		t.Errorf("offsets %v, want one walk then one re-read: %v", l.offsets, want)
	}
}

// A row created ahead of the read pushes one already read onto the next page.
// Dropping the copy leaves the walk a row short of the count, so it's read again.
func TestOffsetListingRereadsARowSkippedByACreate(t *testing.T) {
	withOffsetLimit(t, 2)
	l := &shiftingList{rows: []string{"b", "c", "d"},
		change: func(rows []string) []string { return append([]string{"a"}, rows...) }}
	var diags diag.Diagnostics
	got, ok := listByOffset(&diags, "security groups", identity, l.page)
	if !ok || diags.WarningsCount() != 0 {
		t.Fatal(diags)
	}
	if want := []string{"a", "b", "c", "d"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A list that changes on every walk is known to be incomplete. Returning the
// last walk would let a caller destroy rows that the walk never saw.
func TestOffsetListingThatNeverSettlesReturnsNothing(t *testing.T) {
	withOffsetLimit(t, 2)
	l := &shiftingList{rows: []string{"a", "b", "c"}}
	var walks int
	fetch := func(offset, limit int32) (page[string], error) {
		if offset == 0 {
			walks++
			l.rows = append(l.rows, "n"+strconv.Itoa(walks))
			l.change = func(rows []string) []string { return slices.Delete(rows, 0, 1) }
		}
		return l.page(offset, limit)
	}
	var diags diag.Diagnostics
	got, ok := listByOffset(&diags, "VPCs", identity, fetch)
	if ok || !diags.HasError() || got != nil {
		t.Fatalf("list returned %v, ok %v, diagnostics %v, want no rows and an error", got, ok, diags)
	}
	if walks != 1+offsetRereads {
		t.Errorf("%d walks, want %d", walks, 1+offsetRereads)
	}
}

// Duplicates can leave a walk short of a count that never moved. Both public
// offset reads refuse that partial catalog without blaming count movement or
// promising that a retry will be complete.
func TestUnsettledOffsetCatalogReturnsNoRowsOrMovingCountClaim(t *testing.T) {
	withOffsetLimit(t, 2)
	fetch := func() func(offset, limit int32) (page[string], error) {
		calls := 0
		return func(_, _ int32) (page[string], error) {
			calls++
			total := int64(2)
			return page[string]{items: []string{"a"}, total: &total}, nil
		}
	}

	t.Run("data source list", func(t *testing.T) {
		var diags diag.Diagnostics
		got, ok := listByOffset(&diags, "projects", identity, fetch())
		if ok || got != nil || !diags.HasError() {
			t.Fatalf("list returned %v, ok %v, diagnostics %v, want no rows and an error", got, ok, diags)
		}
		text := diagText(diags)
		for _, unwanted := range []string{"moved between pages", "gives the whole list"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("error makes the old count claim %q: %s", unwanted, text)
			}
		}
	})

	t.Run("identity read", func(t *testing.T) {
		got, err := readByOffsetAt(cappedPager(OffsetPageLimit), "projects", identity, fetch())
		if err == nil || got != nil {
			t.Fatalf("read returned %v, %v, want no rows and an error", got, err)
		}
	})
}

func byOffset[T any](p pager, noun string, fetch func(offset, limit int32) (page[T], error)) ([]T, error) {
	items, err := behavior.ReadOffsetPages(p.size, p.maxPages, offsetPageFetcher(fetch))
	return items, catalogLimitError(err, behavior.ErrOffsetPageLimit, noun, p.maxPages)
}

func offsetPageNumber(n int64) (int32, error) {
	return behavior.OffsetPageNumber(n)
}
