package main

import (
	"cmp"
	"fmt"
	"strconv"
	"time"
)

const (
	operationLimit      = "K0RDENT_OPERATION_TIMEOUT"
	pipelineCreateLimit = "ACC_REAL_PIPELINE_CREATE_TIMEOUT"
	pipelineWaitLimit   = "ACC_REAL_PIPELINE_WAIT_SECONDS"
	pipelineQuotaWait   = "ACC_REAL_PIPELINE_QUOTA_WAIT"
	pipelineAnswerWait  = "ACC_REAL_PIPELINE_ANSWER_WAIT"
	pipelineRefusalWait = "ACC_REAL_PIPELINE_REFUSAL_WAIT"

	// defaultOperationLimit allows for creates that take two and a half hours and
	// for added servers that take more than two hours to become ready.
	defaultOperationLimit = "5h"
)

// The provider's operation timeout is also the fixture's polling window.
// Allow eight operations per CLI test, retaining the existing 24-hour floor.
func hardwareTimeout(e env) (string, string, string, error) {
	raw := cmp.Or(e[operationLimit], e[pipelineCreateLimit], defaultOperationLimit)
	limit, err := time.ParseDuration(raw)
	if err != nil || limit <= 0 || limit%time.Second != 0 || limit > time.Duration(1<<63-1)/8 {
		return "", "", "", fmt.Errorf("%s needs a positive duration in whole seconds that fits the test deadline", operationLimit)
	}
	hours := (max(24*time.Hour, 8*limit)-1)/time.Hour + 1
	return raw, strconv.FormatInt(int64(limit/time.Second), 10), fmt.Sprintf("%dh", hours), nil
}

func applyHardwareTimeout(e env) error {
	duration, seconds, outer, err := hardwareTimeout(e)
	if err != nil {
		return err
	}
	e[operationLimit], e[pipelineCreateLimit], e[pipelineWaitLimit] = duration, duration, seconds
	// A test that creates its next cluster waits for the same servers as the
	// runner does, so it waits as long.
	e[pipelineQuotaWait] = serverWait.String()
	e["TESTACC_REAL_TIMEOUT"], e["SWEEP_TIMEOUT"] = outer, outer
	return nil
}
