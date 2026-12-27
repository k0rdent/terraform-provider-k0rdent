//go:build !testmatrix

package main

import fwprovider "github.com/hashicorp/terraform-plugin-framework/provider"

func serveTestMatrix(string, func() fwprovider.Provider, bool) (bool, error) {
	return false, nil
}
