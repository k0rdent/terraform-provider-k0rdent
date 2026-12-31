package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (k stateKind[T]) awaitDeleted(ctx context.Context, cfg waitConfig, what string, read stateRead[T]) error {
	return k.awaitDeleteCurrent(ctx, cfg, what, func(ctx context.Context) (*T, bool, error) {
		return readWhileDeleting(ctx, read)
	})
}

func (k stateKind[T]) awaitDeleteCurrent(ctx context.Context, cfg waitConfig, what string,
	read func(context.Context) (*T, bool, error)) error {
	noteDeletePoll(ctx)
	var last string
	read = outlasting(read)
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		body, gone, err := read(ctx)
		if body == nil {
			return gone, err
		}
		last, _ = k.state(*body)
		return probeVerdict(k.decide(k.delete, *body))
	})
	return withLastState(err, last)
}

func readWhileDeleting[T any](ctx context.Context, read stateRead[T]) (*T, bool, error) {
	body, resp, raw, err := read(ctx)
	switch {
	case err != nil:
		return nil, false, err
	case isNotFound(resp, raw):
		return nil, true, nil
	case body == nil:
		return nil, false, k0rdent.CheckResponse(resp, raw)
	default:
		return body, false, nil
	}
}

type deleteTarget[T any] struct {
	kind     string
	identity deleteIdentity
	read     stateRead[T]
	uid      func(T) string
	same     func(T) error
	deleting func(T) bool
}

func (d deleteTarget[T]) current(ctx context.Context) (*T, bool, error) {
	body, gone, err := readWhileDeleting(ctx, d.read)
	if gone || err != nil {
		return body, gone, err
	}
	if err := d.checkUID(body); err != nil {
		return nil, false, err
	}
	if gone, err := d.checkSame(body); gone || err != nil {
		return nil, gone, err
	}
	return body, false, nil
}

func (d deleteTarget[T]) checkUID(body *T) error {
	if d.identity.uid == "" {
		return nil
	}
	if body == nil {
		return d.identity.check(d.kind, "")
	}
	if d.uid == nil {
		return nil
	}
	err := d.identity.check(d.kind, d.uid(*body))
	var another anotherObject
	if errors.As(err, &another) {
		another.deleting = d.deleting != nil && d.deleting(*body)
		return another
	}
	return err
}

func (d deleteTarget[T]) checkSame(body *T) (bool, error) {
	if d.same == nil {
		return false, nil
	}
	if body == nil {
		return false, errors.New("the platform did not return an object to confirm before deleting it")
	}
	err := d.same(*body)
	if errors.Is(err, errDeleteTargetGone) {
		return true, nil
	}
	return false, err
}

func (d deleteTarget[T]) verify(ctx context.Context) error {
	if d.identity.uid == "" && d.same == nil {
		return nil
	}
	_, gone, err := d.current(ctx)
	if gone {
		return errDeleteTargetGone
	}
	return err
}

func (d deleteTarget[T]) confirmDelete(ctx context.Context) error {
	live, gone, err := d.current(ctx)
	switch {
	case gone:
		return errDeleteTargetGone
	case err != nil:
		return err
	case d.deleting != nil && live != nil && d.deleting(*live):
		return errDeleteUnderWay
	}
	return nil
}

func (d deleteTarget[T]) withConfirmation(ctx context.Context) context.Context {
	if d.identity.uid == "" && d.same == nil {
		return ctx
	}
	return confirmBeforeResend(ctx, d.verify)
}

func (d deleteTarget[T]) withDeleteConfirmation(ctx context.Context) context.Context {
	if d.identity.uid == "" && d.same == nil {
		return ctx
	}
	return confirmBeforeAnyResend(ctx, d.confirmDelete)
}

func (d deleteTarget[T]) checkThenDelete(ctx context.Context, send func(context.Context) (*http.Response, []byte, error)) (*http.Response, []byte, error) {
	if err := outlastReads(ctx, func() error { return d.verify(ctx) }); err != nil {
		return nil, nil, err
	}
	return send(d.withDeleteConfirmation(ctx))
}
