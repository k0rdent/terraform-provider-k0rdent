//go:build !unix || aix || solaris

package main

import (
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/kindclients"
)

func takeKindClient(string, []kindclients.Client, int) (kindclients.Client, time.Duration, error) {
	return kindclients.Client{}, 0, errHardwarePlatform
}

func becomeCommand(string, []string, []string) error { return errHardwarePlatform }
