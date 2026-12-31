package realapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
)

// readWait limits how long the runner retries a command after a read failure.
const (
	readWaitVariable = "REAL_API_READ_WAIT"
	readWait         = 30 * time.Minute
)

type retryWindow struct {
	limit, pause time.Duration
}

func (w retryWindow) defaults(limit time.Duration) retryWindow {
	if w.limit == 0 {
		w.limit = limit
	}
	if w.pause == 0 {
		w.pause = 5 * time.Second
	}
	return w
}

func (w retryWindow) delay(attempt int) time.Duration {
	return min(time.Duration(attempt)*w.pause, time.Minute)
}

func (r *tfRun) runStep(ctx context.Context, name, sub string, action tfAction) (stepAttempt, string) {
	window := r.readRetry.defaults(readWait)
	var deadline time.Time
	var reasons []string
	log := filepath.Join(r.dir, name+".log")
	for attempt := 1; ; attempt++ {
		result := r.attemptStep(ctx, name, sub, action)
		why := r.canRetryStep(ctx, sub, action, result, log)
		if len(why) == 0 || ctx.Err() != nil {
			return result, retryDetail(attempt-1, reasons)
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(window.limit)
			if !r.until.IsZero() && r.until.Before(deadline) {
				deadline = r.until
			}
		}
		pause := window.delay(attempt)
		if time.Until(deadline) <= pause || sleep(ctx, pause) != nil || !time.Now().Before(deadline) {
			result.stopped = ctx.Err() != nil
			return result, retryDetail(attempt-1, reasons)
		}
		if err := r.waitBeforeDestroy(ctx, sub, action); err != nil {
			return stepAttempt{err: err}, retryDetail(attempt-1, reasons)
		}
		archived := filepath.Join(r.dir, fmt.Sprintf("%s-try-%d.log", name, attempt))
		if err := os.Rename(log, archived); err != nil {
			r.o.warn("could not keep %s before retrying: %v", log, err)
			return result, retryDetail(attempt-1, reasons)
		}
		for _, reason := range why {
			if !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
	}
}

func (r *tfRun) canRetryStep(ctx context.Context, sub string, action tfAction, result stepAttempt, log string) []string {
	exit, ok := result.err.(*exec.ExitError)
	if !r.hardware || result.stopped || !ok || exit.ExitCode() <= 0 {
		return nil
	}
	switch {
	case action.operation == tfPlan, action.operation == tfDestroy, action.operation == tfApply && action.file == "":
		raw := readText(log)
		why := passingErrors(raw, action.operation != tfPlan)
		if len(why) != 0 && action.operation == tfApply {
			if needed := vpcRetryOwners(commandErrors(raw)); len(needed) != 0 {
				if err := r.verifyVPCRetry(ctx, sub, log, needed); err != nil {
					r.o.warn("could not verify the VPC delay before repeating Terraform: %v", err)
					return nil
				}
			}
		}
		return why
	}
	return nil
}

func retryDetail(tries int, reasons []string) string {
	if tries == 0 {
		return ""
	}
	return fmt.Sprintf(", after %d earlier tries: %s", tries, strings.Join(reasons, " | "))
}

func stepLogs(dir, step string) string {
	var logs strings.Builder
	for attempt := 1; ; attempt++ {
		name := fmt.Sprintf("%s-try-%d.log", step, attempt)
		raw, err := readTreeFile(dir, name)
		if err != nil {
			break
		}
		logs.Write(raw)
		logs.WriteByte('\n')
	}
	logs.WriteString(readText(filepath.Join(dir, step+".log")))
	return logs.String()
}

func (hw *hwRun) preflightGet(ctx context.Context, call func(context.Context) (*http.Response, error)) ([]byte, error) {
	return preflightRead(ctx, hw.preflightRetry, func(ctx context.Context) ([]byte, error) {
		resp, body, err := readResponse(ctx, call)
		if resp != nil && resp.StatusCode != http.StatusOK {
			return body, k0rdent.NewAPIError(resp, body)
		}
		return body, err
	})
}

func preflightJSON[T any](ctx context.Context, hw *hwRun, call func(context.Context) (*http.Response, error)) (T, error) {
	var result T
	body, err := hw.preflightGet(ctx, call)
	if err == nil {
		err = json.Unmarshal(body, &result)
	}
	return result, err
}

// preflightRead repeats a read until it answers or the window ends. A read that
// the end cuts off says only that, so the error keeps the last full failure.
func preflightRead[T any](ctx context.Context, retry retryWindow, read func(context.Context) (T, error)) (T, error) {
	window := retry.defaults(10 * time.Minute)
	ctx, cancel := context.WithTimeout(ctx, window.limit)
	defer cancel()
	var last error
	for attempt := 1; ; attempt++ {
		value, err := read(ctx)
		if !transientRead(err) {
			return value, err
		}
		if ctx.Err() == nil {
			last = err
		} else {
			err = errors.Join(last, err)
		}
		if sleep(ctx, window.delay(attempt)) != nil {
			return value, errors.Join(err, ctx.Err())
		}
		if ctx.Err() != nil {
			return value, errors.Join(err, ctx.Err())
		}
	}
}

func transientRead(err error) bool {
	if api, ok := errors.AsType[*k0rdent.APIError](err); ok && api.StatusCode/100 != 2 && api.StatusCode != 0 {
		return passingStatus(api.StatusCode)
	}
	if errors.Is(err, poolcapacity.ErrReservationUnread) {
		return true
	}
	var op *net.OpError
	network := errors.As(err, &op)
	timed, isNet := errors.AsType[net.Error](err)
	return network || isNet && timed.Timeout() || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
