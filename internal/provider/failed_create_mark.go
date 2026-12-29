package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
)

// The replacement guard exempts only this computed path.
var failedCreateReplacementPath = path.Root(nameState)

// replacesFailedKey marks a planned replacement of a failed create. The second
// plan and the delete half get it with the private data.
var replacesFailedKey = privateKey[bool]{"replaces_failed_create", "the replacement of a failed create"}

func replacesFailed(ctx context.Context, private privateState) bool {
	marked, _ := replacesFailedKey.get(ctx, private)
	return marked
}

// replacesOverState lets the replacement guard pass a replacement over `state`.
// Only planFailedCreate plans one.
func replacesOverState(_ context.Context, p path.Path, _ privateState) bool {
	return p.Equal(failedCreateReplacementPath)
}
