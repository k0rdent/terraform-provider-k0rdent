//go:build testmatrix

package main

import (
	"os"

	fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func serveTestMatrix(address string, factory func() fwprovider.Provider, debug bool) (bool, error) {
	if file := os.Getenv(testmatrix.RecordEnv); file != "" {
		return true, testmatrix.Serve(address, factory, file, os.Getenv(testmatrix.TestEnv), debug)
	}
	if token := os.Getenv(testmatrix.RejectPlannedPrivateTokenEnv); token != "" {
		return true, testmatrix.ServePlannedPrivateToken(address, factory, token, debug)
	}
	return false, nil
}
