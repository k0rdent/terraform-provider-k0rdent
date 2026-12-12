package main

import (
	"context"
	"flag"
	"log"
	"os"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// version is overridden at release time via -ldflags.
var version = "dev"

func main() {
	var debug bool
	flag.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	flag.Parse()

	opts := providerserver.ServeOpts{
		Address: provider.RegistryAddress(),
		Debug:   debug,
	}

	if file := os.Getenv(testmatrix.RecordEnv); file != "" {
		if err := testmatrix.Serve(opts.Address, provider.New(version), file, os.Getenv(testmatrix.TestEnv), debug); err != nil {
			log.Fatal(strconv.Quote(err.Error()))
		}
		return
	}

	if err := providerserver.Serve(context.Background(), provider.New(version), opts); err != nil {
		log.Fatal(strconv.Quote(err.Error()))
	}
}
