package provider

import (
	"context"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// madeUpID is the form of every ID v0.1.0 made up, and of a derived one. This
// version makes up longer ones (see newCreateKey). An apply can't tell which
// objects its state holds, so in the shorter form it would report every object
// that another address made this way as a leftover.
var madeUpID = regexp.MustCompile(`^tf-[0-9a-f]{16}$`)

const maxNamedLeftovers = 5

// leftover represents a listed object that an earlier run may have created.
// The zero value represents an object owned by the platform.
type leftover struct {
	id, uid, token, state string
}

// leftoversIn turns a kind's list into one of possible leftovers. A list that
// can't be read gives none, because the create doesn't depend on it.
func leftoversIn[T any](list func(context.Context, *diag.Diagnostics) ([]T, bool), as func(T) leftover) func(context.Context) []leftover {
	return func(ctx context.Context) []leftover {
		var unread diag.Diagnostics
		rows, ok := list(ctx, &unread)
		if !ok || unread.HasError() {
			tflog.Debug(ctx, "the search for leftovers of v0.1.0 couldn't read a list")
			return nil
		}
		out := make([]leftover, 0, len(rows))
		for _, row := range rows {
			out = append(out, as(row))
		}
		return out
	}
}
