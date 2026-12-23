package provider

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestProjectDeleteChecksEveryHoldingPage(t *testing.T) {
	for _, collection := range []string{"clusters", "instance-groups", "file-stores"} {
		t.Run(collection, func(t *testing.T) {
			testProjectHoldingPages(t, collection)
		})
	}
}

type holdingOutcome int

const (
	inventoryUnread holdingOutcome = iota
	inventoryHeld
	inventoryEmpty
)

type holdingPageCase struct {
	name          string
	first, second map[string]any
	wantOffsets   []string
	want          holdingOutcome
}

func testProjectHoldingPages(t *testing.T, collection string) {
	t.Helper()
	row := func(id string, total int) map[string]any {
		body := holdsBody(collection, []any{map[string]any{"id": id, "state": "active"}})
		body["totalCount"] = total
		return body
	}
	empty := holdsBody(collection, []any{})
	empty["offset"], empty["limit"] = 0, OffsetPageLimit
	unnamed := holdsBody(collection, []any{map[string]any{"state": "active"}})
	unnamed["totalCount"] = 2
	missingTotal := holdsBody(collection, []any{})
	delete(missingTotal, "totalCount")
	malformedTotal := holdsBody(collection, []any{})
	malformedTotal["totalCount"] = "0"
	negativeTotal := holdsBody(collection, []any{})
	negativeTotal["totalCount"] = -1
	cursor := holdsBody(collection, []any{})
	cursor["nextPageToken"] = "more"
	emptyCursor := holdsBody(collection, []any{})
	emptyCursor["nextPageToken"] = ""
	wrongOffset := holdsBody(collection, []any{})
	wrongOffset["offset"] = 1
	invalidLimit := holdsBody(collection, []any{})
	invalidLimit["limit"] = OffsetPageLimit - 1
	nullRows := holdsBody(collection, nil)

	// Only FileStorePage allows the server to omit the array when the total is zero.
	omitted := inventoryUnread
	if collection == "file-stores" {
		omitted = inventoryEmpty
	}

	// An unsettled inventory gets two walks, each with up to three rereads.
	one := []string{"0"}
	two := []string{"0", "1"}
	for _, tc := range []holdingPageCase{
		{"empty project", empty, nil, one, inventoryEmpty},
		{"omitted array with zero total", map[string]any{"totalCount": 0}, nil, one, omitted},
		{"null array with zero total", nullRows, nil, one, inventoryUnread},
		{"second holding after a short page", row("first", 2), row("second", 2), two, inventoryHeld},
		{"second page not found", row("first", 2), nil, two, inventoryUnread},
		{"missing total", missingTotal, nil, one, inventoryUnread},
		{"malformed total", malformedTotal, nil, one, inventoryUnread},
		{"negative total", negativeTotal, nil, one, inventoryUnread},
		{"cursor on an offset page", cursor, nil, one, inventoryUnread},
		{"empty cursor on an offset page", emptyCursor, nil, one, inventoryUnread},
		{"wrong offset", wrongOffset, nil, one, inventoryUnread},
		{"wrong limit", invalidLimit, nil, one, inventoryUnread},
		{"missing total on the second page", row("first", 2), missingTotal, two, inventoryUnread},
		{"missing array on the second page", row("first", 2), map[string]any{"totalCount": 2}, two, inventoryUnread},
		{"missing holding ID on the second page", row("first", 2), unnamed, two, inventoryUnread},
		{"more rows than reported", row("first", 0), nil, one, inventoryUnread},
		{"empty before the total", incompleteHoldingsBody(collection, []any{}), nil, slices.Repeat(one, 8), inventoryUnread},
		{"duplicate across pages", row("first", 2), row("first", 2), slices.Repeat(two, 8), inventoryUnread},
		{"total changes", row("first", 3), row("second", 2), slices.Repeat(two, 8), inventoryUnread},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, collection)
		})
	}
}

func (tc holdingPageCase) check(t *testing.T, collection string) {
	t.Helper()
	api := leftovers(false)
	var offsets []string
	api.holdsPage = func(kind string, r *http.Request) (int, map[string]any) {
		if kind != collection {
			return http.StatusOK, holdsBody(kind, []any{})
		}
		q := r.URL.Query()
		if q.Has("pageSize") || q.Has("pageToken") || q.Get("limit") != strconv.Itoa(OffsetPageLimit) || q.Get("includeTotal") != "true" {
			t.Errorf("expected offset paging with a total, got %s", r.URL.RawQuery)
		}
		offsets = append(offsets, q.Get("offset"))
		if q.Get("offset") == "0" {
			return http.StatusOK, tc.first
		}
		if tc.second == nil {
			return http.StatusNotFound, projectError(http.StatusNotFound, "NOT_FOUND", "cannot read the next page")
		}
		return http.StatusOK, tc.second
	}
	resp := deleteProject(t, api)
	if !slices.Equal(offsets, tc.wantOffsets) {
		t.Errorf("requested offsets %q, want %q", offsets, tc.wantOffsets)
	}
	tc.checkDelete(t, collection, api.calls, diagText(resp.Diagnostics.Errors()))
}

func (tc holdingPageCase) checkDelete(t *testing.T, collection string, calls []string, errs string) {
	t.Helper()
	deletes := 0
	for _, call := range calls {
		if strings.HasPrefix(call, "DELETE ") {
			deletes++
		}
	}
	if tc.want == inventoryEmpty {
		if errs != "" || deletes != 1 {
			t.Errorf("expected one successful DELETE, got %d with errors %q", deletes, errs)
		}
		return
	}
	if deletes != 0 || errs == "" {
		t.Fatalf("expected a refusal without DELETE, got %d deletes and errors %q", deletes, errs)
	}
	if tc.want == inventoryHeld {
		if !strings.Contains(errs, "`first`") || !strings.Contains(errs, "`second`") || strings.Contains(errs, "Couldn't check") {
			t.Errorf("expected both holdings in the refusal, got %s", errs)
		}
		return
	}
	noun := strings.ReplaceAll(collection, "-", " ")
	if !strings.Contains(errs, "Couldn't check what project") || !strings.Contains(errs, noun+": ") || strings.Contains(errs, "`first`") {
		t.Errorf("expected an unread %s list without partial holdings, got %s", noun, errs)
	}
}
