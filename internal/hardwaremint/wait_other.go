//go:build !unix || aix || solaris

package hardwaremint

import (
	"context"
	"errors"
)

func Wait(context.Context, string) error {
	return errors.New("hardware sign-in pacing is unsupported on this platform")
}
