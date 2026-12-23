package filestore

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Client reads and writes file stores through a generated wire client and
// applies Policy to every attempt.
type Client struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

const getFileStoreOperation = "getFileStore"

var fileStoreRoute = k0rdent.Operations[getFileStoreOperation].Route()

// StoreWatch reads one file store repeatedly and remembers the UID it saw
// first, so a replaced store is reported instead of returned.
type StoreWatch struct {
	client              Client
	region, project, id string
	uid                 string
	identityErr         error
}

// WatchFileStore uses the expected UID or learns it from the first read with a UID.
func (c Client) WatchFileStore(region, project, id, uid string) *StoreWatch {
	return &StoreWatch{client: c, region: region, project: project, id: id, uid: uid}
}

// Read fetches the store once. A reply whose UID differs from the one learned
// earlier is refused, remembered for IdentityError, and returned as an error
// with an empty response.
func (w *StoreWatch) Read(ctx context.Context) (*FileStore, behavior.Response, error) {
	store, answer, err := w.client.readFileStore(ctx, w.region, w.project, w.id)
	if err != nil {
		return nil, answer, err
	}
	if mismatch := w.confirmIdentity(store, answer); mismatch != nil {
		w.identityErr = mismatch
		return nil, behavior.Response{}, mismatch
	}
	return store, answer, nil
}

// IdentityError reports a UID refusal even if the caller's wait stopped early.
func (w *StoreWatch) IdentityError() error { return w.identityErr }

func (w *StoreWatch) confirmIdentity(store *FileStore, answer behavior.Response) error {
	if w.uid == "" {
		if store.Uid != nil {
			w.uid = store.Uid.String()
		}
		return nil
	}
	if store.Uid != nil && store.Uid.String() == w.uid {
		return nil
	}
	message := "response reports a different file store UID"
	if store.Uid == nil {
		message = "response did not confirm the file store UID"
	}
	return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, getFileStoreOperation, message)
}

// GetFileStore preserves the HTTP answer so callers can distinguish a service 404 from a gateway error.
func (c Client) GetFileStore(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (FileStore, behavior.Response, error) {
	store, answer, err := c.readFileStore(ctx, region, project, id, edits...)
	if err != nil {
		return FileStore{}, answer, err
	}
	return *store, answer, nil
}

// FileStoreReader reads a named store without retaining the UID between calls.
func (c Client) FileStoreReader(region, project, id string) func(context.Context) (*FileStore, behavior.Response, error) {
	return func(ctx context.Context) (*FileStore, behavior.Response, error) {
		return c.readFileStore(ctx, region, project, id)
	}
}

func (c Client) readFileStore(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (*FileStore, behavior.Response, error) {
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodGet, getFileStoreOperation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetFileStore(ctx, region, project, id, edits...)
	})
	if err != nil {
		return nil, answer, err
	}
	store, err := behavior.Decode[FileStore](answer, getFileStoreOperation, http.StatusOK)
	if err != nil {
		return nil, answer, err
	}
	if !fileStoreMatches(store, region, project, id) {
		return nil, behavior.Response{}, fileStoreScopeError(answer, getFileStoreOperation)
	}
	return &store, answer, nil
}

// ListFileStores reads one page and refuses a reply whose rows sit outside the
// named region and project or whose cursor answers an offset request.
func (c Client) ListFileStores(ctx context.Context, region, project string, params *k0rdent.ListFileStoresParams, edits ...k0rdent.RequestEditorFn) (Page, error) {
	const operation = "listFileStores"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListFileStores(ctx, region, project, params, edits...)
	})
	if err != nil {
		return Page{}, err
	}
	page, err := behavior.Decode[Page](answer, operation, http.StatusOK)
	if err != nil {
		return Page{}, err
	}
	query := valueOr(params, k0rdent.ListFileStoresParams{})
	paged := page.pagingPage()
	if problem := paged.PagingProblem(pagingOf(query), query.IncludeTotal); problem != "" {
		return Page{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, problem)
	}
	if page.FileStores == nil && valueOr(query.IncludeTotal, false) {
		// The counted page may omit fileStores, but its array is never nullable.
		var fields struct {
			FileStores json.RawMessage `json:"fileStores"`
		}
		if err := json.Unmarshal(answer.Body, &fields); err != nil || fields.FileStores != nil {
			return Page{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response contains a null fileStores array")
		}
	}
	for _, store := range paged.Items {
		if !fileStoreMatches(store, region, project, "") {
			return Page{}, fileStoreScopeError(answer, operation)
		}
	}
	return page, nil
}

func fileStoreMatches(store FileStore, region, project, id string) bool {
	if store.Id != "" {
		if id != "" && store.Id != id {
			return false
		}
		id = store.Id
	}
	return fileStoreLinkMatches(store.SelfLink, region, project, id)
}

func fileStoreLinkMatches(selfLink *string, region, project, id string) bool {
	if selfLink == nil {
		return true
	}
	link, known := fileStoreRoute.Params(*selfLink)
	return !known || (link["region"] == region && link["project"] == project && (id == "" || link["id"] == id))
}

func fileStoreScopeError(answer behavior.Response, operation string) *k0rdent.APIError {
	return k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation,
		"response identifies a different file store or scope")
}

type writeScopeError struct{ *k0rdent.APIError }

// Unwrap exposes the embedded API error so errors.As and errors.Is reach the
// refusal.
func (e *writeScopeError) Unwrap() error { return e.APIError }

// IsWriteScopeMismatch reports whether err covers a create or update reply that
// identified another file store or scope.
func IsWriteScopeMismatch(err error) bool {
	var mismatch *writeScopeError
	return errors.As(err, &mismatch)
}

// CreateFileStore sends the request and decodes the created store from the 201
// reply. A reply for another store or scope is refused and IsWriteScopeMismatch
// reports it.
func (c Client) CreateFileStore(ctx context.Context, region, project string, body k0rdent.FileStoreCreateRequest, edits ...k0rdent.RequestEditorFn) (FileStore, behavior.Response, error) {
	const operation = "createFileStore"
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodPost, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.CreateFileStore(ctx, region, project, body, edits...)
	})
	var id string
	if body.Id != nil {
		id = *body.Id
	}
	return readWriteReceipt(answer, err, operation, http.StatusCreated, region, project, id)
}

// UpdateFileStore sends the update and decodes the store from the 200 reply. A
// reply for another store or scope is refused and IsWriteScopeMismatch reports
// it.
func (c Client) UpdateFileStore(ctx context.Context, region, project, id string, body k0rdent.FileStoreUpdateRequest, edits ...k0rdent.RequestEditorFn) (FileStore, behavior.Response, error) {
	const operation = "updateFileStore"
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodPatch, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.UpdateFileStore(ctx, region, project, id, body, edits...)
	})
	return readWriteReceipt(answer, err, operation, http.StatusOK, region, project, id)
}

// DeleteFileStore sends the delete and returns the HTTP answer with any refusal
// error, so the caller can read the status and body.
func (c Client) DeleteFileStore(ctx context.Context, region, project, id string, params *k0rdent.DeleteFileStoreParams, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, c.Policy, http.MethodDelete, "deleteFileStore", func(ctx context.Context) (*http.Response, error) {
		return c.Wire.DeleteFileStore(ctx, region, project, id, params, edits...)
	})
}

func readWriteReceipt(answer behavior.Response, err error, operation string, status int, region, project, id string) (FileStore, behavior.Response, error) {
	if err != nil {
		return FileStore{}, answer, err
	}
	store, err := behavior.Decode[FileStore](answer, operation, status)
	if err != nil {
		return FileStore{}, behavior.Response{}, err
	}
	if !fileStoreMatches(store, region, project, id) {
		return FileStore{}, behavior.Response{}, &writeScopeError{fileStoreScopeError(answer, operation)}
	}
	return store, answer, nil
}
