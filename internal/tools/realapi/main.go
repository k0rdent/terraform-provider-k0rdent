package main

import (
	"os"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func main() {
	os.Exit(realapi.Main(os.Args[1:], os.Stdout, os.Stderr))
}
