package fake

import (
	"errors"
	"fmt"
	"net"
	"net/http"
)

type commandCatalog struct {
	kind, hardware, withoutStorage, vpcWait bool
	reservations                            string
}

func newCommandState(cfg commandCatalog) (*state, error) {
	s := newState()
	s.workloadNodes = cfg.hardware
	if cfg.withoutStorage {
		s.shareTypes = nil
	}
	if cfg.kind || cfg.hardware {
		s.catalog = append(s.catalog, walkthroughPoolType())
	}
	if cfg.hardware {
		s.catalog = append(s.catalog, walkthroughOneWorkerType(), walkthroughControlPlaneType())
		for i := range s.catalog {
			// Hardware reserves servers for every pool of these.
			s.catalog[i].reservesPools = s.catalog[i].ownControlPlane
		}
	}
	if cfg.kind {
		seedKindCatalog(s.catalog)
	}
	if cfg.vpcWait {
		s.catalog = append(s.catalog, cloneCatalog(vpcWaitTestCatalog)...)
	}
	if err := reserveClusterTypes(s.catalog, cfg.reservations); err != nil {
		return nil, err
	}
	return s, nil
}

func commandMiddleware(validate bool) ([]func(http.Handler) http.Handler, error) {
	if !validate {
		return nil, nil
	}
	middleware, err := contractRequests()
	if err != nil {
		return nil, err
	}
	return []func(http.Handler) http.Handler{middleware}, nil
}

func validateCommandInputs(addr, secrets string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("-addr %q is not host:port: %w", addr, err)
	}
	if !isLoopback(host) {
		return fmt.Errorf("-addr %q is not a loopback address, and this process mints tokens", addr)
	}
	if secrets == "" {
		return errors.New("-secrets-file is required. Each run makes its own credentials and writes them there for the harness to read. See guard.go")
	}
	return nil
}
