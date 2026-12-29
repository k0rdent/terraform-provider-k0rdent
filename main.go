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
)

// version is overridden at release time via -ldflags.
var version = "dev"

func main() {
	opts := providerserver.ServeOpts{Address: provider.RegistryAddress()}
	if err := run(os.Args[1:], tf6server.Serve, opts); err != nil {
		log.Fatal(strconv.Quote(err.Error()))
	}
}

func run(args []string, serve providerServe, opts providerserver.ServeOpts) (err error) {
	var debug bool
	flags := flag.NewFlagSet("k0rdent", flag.ContinueOnError)
	flags.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	if parseErr := flags.Parse(args); parseErr != nil {
		if errors.Is(parseErr, flag.ErrHelp) {
			return nil
		}
		return parseErr
	}
	opts.Debug = debug
	if !debug {
		surviveSIGTERM()
	}
	factory, closeStore := provider.NewForCLI(version)
	defer func() {
		if closeErr := closeStore(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	if handled, testErr := serveTestMatrix(opts.Address, factory, debug); handled {
		return testErr
	}

	var serverOpts []tf6server.ServeOpt
	if opts.Debug {
		serverOpts = append(serverOpts, tf6server.WithManagedDebug())
	}
	server := func() tfprotov6.ProviderServer {
		return provider.WrapProtocolServer(providerserver.NewProtocol6(factory())())
	}

	if err := validateProviderServeOpts(opts); err != nil {
		return err
	}
	return serve(opts.Address, server, serverOpts...)
}

type providerServe func(string, func() tfprotov6.ProviderServer, ...tf6server.ServeOpt) error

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
