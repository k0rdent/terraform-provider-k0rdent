package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// version is overridden at release time via -ldflags.
var version = "dev"

func main() {
	opts := providerserver.ServeOpts{Address: provider.RegistryAddress()}
	if err := run(os.Args[1:], tf6server.Serve, opts); err != nil {
		log.Fatal(strconv.Quote(err.Error()))
	}
}

func run(args []string, serve providerServe, opts providerserver.ServeOpts) error {
	var debug bool
	flags := flag.NewFlagSet("k0rdent", flag.ContinueOnError)
	flags.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	opts.Debug = debug

	if file := os.Getenv(testmatrix.RecordEnv); file != "" {
		return testmatrix.Serve(opts.Address, provider.New(version), file, os.Getenv(testmatrix.TestEnv), debug)
	}

	var serverOpts []tf6server.ServeOpt
	if opts.Debug {
		serverOpts = append(serverOpts, tf6server.WithManagedDebug())
	}
	return serveProvider(opts, serve, serverOpts...)
}

type providerServe func(string, func() tfprotov6.ProviderServer, ...tf6server.ServeOpt) error

func serveProvider(opts providerserver.ServeOpts, serve providerServe, serverOpts ...tf6server.ServeOpt) error {
	if err := validateProviderServeOpts(opts); err != nil {
		return err
	}
	return serve(opts.Address, providerServerFactory, serverOpts...)
}

func providerServerFactory() tfprotov6.ProviderServer {
	return provider.WrapProtocolServer(providerserver.NewProtocol6(provider.New(version)())())
}

func validateProviderServeOpts(opts providerserver.ServeOpts) error {
	if opts.Address == "" {
		return fmt.Errorf("unable to validate ServeOpts: Address must be provided")
	}
	parts := strings.Split(opts.Address, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return fmt.Errorf("unable to validate ServeOpts: unable to validate Address: "+
			"expected hostname/namespace/type format, got: %s", opts.Address)
	}
	if opts.ProtocolVersion != 0 && opts.ProtocolVersion != 5 && opts.ProtocolVersion != 6 {
		return fmt.Errorf("unable to validate ServeOpts: ProtocolVersion, if set, must be 5 or 6")
	}
	return nil
}
