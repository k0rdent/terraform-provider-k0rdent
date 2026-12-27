package provider

import (
	"errors"
	"fmt"
	"math"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

type page[T any] struct {
	items []T
	next  *string
	total *int64
}

func rowsOf[T any](p *[]T) []T {
	if p == nil {
		return nil
	}
	return *p
}

type pager struct{ size, maxPages int }

const (
	catalogPageSize = 500
	maxCatalogPages = 40
)

var catalog = pager{size: catalogPageSize, maxPages: maxCatalogPages}

var OffsetPageLimit = catalogPageSize

func listByToken[T any](diags *diag.Diagnostics, noun string, fetch func(token *string, size *int) (page[T], error)) ([]T, bool) {
	return listByTokenAt(diags, catalog, noun, fetch)
}

func cappedPager(size int) pager {
	rows := catalogPageSize * maxCatalogPages
	return pager{size: size, maxPages: 1 + (rows-1)/max(1, size)}
}

func listByTokenAt[T any](diags *diag.Diagnostics, p pager, noun string, fetch func(token *string, size *int) (page[T], error)) ([]T, bool) {
	items, err := byToken(p, noun, fetch)
	if err != nil {
		addListError(diags, noun, err)
		return nil, false
	}
	return items, true
}

func listByOffset[T any](diags *diag.Diagnostics, noun string, key func(T) string, fetch func(offset, limit int32) (page[T], error)) ([]T, bool) {
	items, settled, err := settledByOffset(noun, key, fetch)
	if err != nil {
		addListError(diags, noun, err)
		return nil, false
	}
	if !settled {
		diags.AddWarning(fmt.Sprintf("The list of %s changed while it was read", noun),
			fmt.Sprintf("The platform's count of %s moved between pages on each of %d reads, so a row "+
				"created or deleted meanwhile may be missing from this list or still in it. This is "+
				"the list as last read. Reading it again once the changes stop gives the whole list.",
				noun, 1+offsetRereads))
	}
	return items, true
}

func readByOffset[T any](noun string, key func(T) string, fetch func(offset, limit int32) (page[T], error)) ([]T, error) {
	items, _, err := settledByOffset(noun, key, fetch)
	return items, err
}

const offsetRereads = 3

func settledByOffset[T any](noun string, key func(T) string, fetch func(offset, limit int32) (page[T], error)) (rows []T, settled bool, err error) {
	for range 1 + offsetRereads {
		var (
			total *int64
			moved bool
		)
		items, err := byOffset(cappedPager(OffsetPageLimit), noun, func(offset, limit int32) (page[T], error) {
			got, err := fetch(offset, limit)
			if got.total != nil {
				moved = moved || (total != nil && *total != *got.total)
				total = got.total
			}
			return got, err
		})
		if err != nil {
			return nil, false, err
		}
		rows = firstOfEach(items, key)
		if total == nil || (!moved && int64(len(rows)) >= *total) {
			return rows, true, nil
		}
	}
	return rows, false, nil
}

func firstOfEach[T any](items []T, key func(T) string) []T {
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

func byToken[T any](p pager, noun string, fetch func(token *string, size *int) (page[T], error)) ([]T, error) {
	var (
		all   []T
		token *string
	)
	for range p.maxPages {
		size := p.size
		got, err := fetch(token, &size)
		if err != nil {
			return nil, err
		}
		all = append(all, got.items...)
		// An empty page with a token is not the end. Only the token says so.
		if got.next == nil || *got.next == "" {
			return all, nil
		}
		token = got.next
	}
	return nil, errListDidNotEnd{noun: noun, maxPages: p.maxPages}
}

func byOffset[T any](p pager, noun string, fetch func(offset, limit int32) (page[T], error)) ([]T, error) {
	limit, err := offsetPageNumber(int64(p.size))
	if err != nil || limit == 0 {
		return nil, fmt.Errorf("page size %d is outside the supported range", p.size)
	}
	var all []T
	for range p.maxPages {
		offset, err := offsetPageNumber(int64(len(all)))
		if err != nil {
			return nil, err
		}
		got, err := fetch(offset, limit)
		if err != nil {
			return nil, err
		}
		all = append(all, got.items...)
		switch {
		// Stop even when totalCount disagrees, or an empty page could keep the walk open.
		case len(got.items) == 0:
			return all, nil
		case got.total == nil && len(got.items) < p.size:
			return all, nil
		case got.total != nil && int64(len(all)) >= *got.total:
			return all, nil
		}
	}
	return nil, errListDidNotEnd{noun: noun, maxPages: p.maxPages}
}

func offsetPageNumber(n int64) (int32, error) {
	if n < 0 || n > math.MaxInt32 {
		return 0, fmt.Errorf("page value %d is outside the supported range", n)
	}
	return int32(n), nil
}

type errListDidNotEnd struct {
	noun     string
	maxPages int
}

func (e errListDidNotEnd) Error() string {
	return fmt.Sprintf("The platform was still reporting more %s after %d pages. Reading further "+
		"could loop, so nothing is returned rather than a list that's silently partial.", e.noun, e.maxPages)
}

func unreadPage(resp *http.Response, body []byte) error { return pageResponse{resp, body} }

type pageResponse struct {
	resp *http.Response
	body []byte
}

func (r pageResponse) Error() string { return responseError(r.resp, r.body).Error() }

func refusePage(summary, detail string) error { return pageRefusal{summary, detail} }

type pageRefusal struct{ summary, detail string }

func (r pageRefusal) Error() string { return r.detail }

func addListError(diags *diag.Diagnostics, noun string, err error) {
	var (
		refusal pageRefusal
		resp    pageResponse
		unended errListDidNotEnd
	)
	switch {
	case errors.As(err, &refusal):
		diags.AddError(refusal.summary, refusal.detail)
	case errors.As(err, &resp):
		addAPIError(diags, apiCall("list the "+noun), resp.resp, resp.body, nil)
	case errors.As(err, &unended):
		diags.AddError(fmt.Sprintf("The list of %s did not end", noun), unended.Error())
	default:
		addAPIError(diags, apiCall("list the "+noun), nil, nil, err)
	}
}

func listPageFromResponse[T, P any](response json200Response[P], err error, toPage func(*P) page[T]) (page[T], error) {
	payload, resp, raw, err := readJSON200(response, err)
	if err != nil {
		return page[T]{}, err
	}
	if payload == nil {
		return page[T]{}, unreadPage(resp, raw)
	}
	return toPage(payload), nil
}
