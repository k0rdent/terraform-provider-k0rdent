//go:build !unix || aix || solaris

package realapi

import (
	"errors"
	"os"
)

func LockHardwareChildren(string) (*os.File, error) {
	return nil, errors.New("the hardware child lock is unsupported on this platform")
}
