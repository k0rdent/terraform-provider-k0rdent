package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// countSends counts how often the write permit lets a request go out. The
// transport asks it again before each resend.
func countSends(ctx context.Context) (context.Context, *int) {
	sends := new(int)
	permit := ctx.Value(permitKey{})
	return withPermit(ctx, func(ctx context.Context) error {
		err := ownershipGate(context.WithValue(ctx, permitKey{}, permit))
		if err == nil {
			*sends++
		}
		return err
	}), sends
}

// neverLanded reports whether a failed write surely changed nothing: it never
// went out, or it went out once and the platform refused it. After a resend,
// the attempt before it can have landed.
func neverLanded(sends int, answer *http.Response, err error) bool {
	status := statusOf(answer)
	refused := !unanswered(answer, err) && status/100 == 4 && status != http.StatusRequestTimeout
	return sends == 0 || sends == 1 && refused
}

// withoutAnswer is err, unless it's what the platform answered. The client
// returns a refusal as an error, and a refusal isn't a lost answer.
func withoutAnswer(err error) error {
	var answered *k0rdent.APIError
	if errors.As(err, &answered) {
		return nil
	}
	return err
}
