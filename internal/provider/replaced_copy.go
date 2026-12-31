package provider

import "context"

type replacingKey struct{}

func replacing(ctx context.Context) context.Context {
	return context.WithValue(ctx, replacingKey{}, true)
}

// deletesReplaced reports whether a planned delete is of a deposed copy that
// this apply replaced. A destroy makes nothing, so its deletes never are.
func deletesReplaced(ctx context.Context) bool {
	return ctx.Value(replacingKey{}) != nil
}
