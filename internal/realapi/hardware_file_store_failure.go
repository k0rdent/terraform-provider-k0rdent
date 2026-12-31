package realapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const realFull = "real/" + fullEverything

func onlyWalkthroughStoreExits(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, part := range joined.Unwrap() {
			if !onlyWalkthroughStoreExits(part) {
				return false
			}
		}
		return true
	}
	exit, ok := err.(tfStepExit)
	return ok && exit.code == 1 && (exit.label == realFull+"-apply" || exit.label == realFull+"-destroy") &&
		OnlyFileStoreErrors(readText(exit.log))
}

// The results include destroys and checks whose failure isn't propagated by
// the walkthrough. All reported failures have to belong to this store.
func (hw *hwRun) reportFileStoreFailure(ctx context.Context) error {
	binding := sweepListFromEnv(os.Getenv)
	if binding.Path == "" || !hw.onlyFileStoreResults() {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	api, err := hw.reader()
	if err != nil {
		return fmt.Errorf("%s: %w", WalkthroughCleanupUnconfirmed, err)
	}
	detail, err := CheckWalkthroughFileStoreFailure(ctx, api, binding, hw.region, hw.project, hw.id, true)
	if err != nil {
		return fmt.Errorf("%s after %s failed: %w", WalkthroughCleanupUnconfirmed, detail, err)
	}
	hw.o.say("%s%s", WalkthroughFileStoreFailure, detail)
	return fail("%s failed", detail)
}

func (hw *hwRun) onlyFileStoreResults() bool {
	var found bool
	for line := range strings.Lines(readText(hw.results)) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "FAIL" && fields[0] != "STOP" {
			continue
		}
		if fields[0] == "STOP" {
			return false
		}
		var log string
		switch fields[1] {
		case realFull + "-apply", realFull + "-destroy":
			log = fields[1] + ".log"
		case "cleanup":
			if len(fields) < 4 || fields[2] != realFull {
				return false
			}
			log = realFull + "-cleanup.log"
			if fields[3] == filepath.Join(hw.dir, realFull+"-cleanup-retry.log") {
				log = realFull + "-cleanup-retry.log"
			}
		default:
			return false
		}
		if !OnlyFileStoreErrors(readText(filepath.Join(hw.dir, log))) {
			return false
		}
		found = true
	}
	return found
}
