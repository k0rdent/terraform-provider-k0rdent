package provider

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	relayBodyLimit = 4 << 20

	relayMaxMargin = time.Minute

	relayMaxFetchGap = 10 * time.Second

	relayFreshFor = time.Minute
)

var errRelayRejected = errors.New("the cluster refused the token, and the relay has already fetched once for it")

type relayFetch func(ctx context.Context) (kubeconfigConnection, error)

type relayUpstream struct {
	conn      kubeconfigConnection
	url       *url.URL
	transport *http.Transport

	fetched        time.Time
	expires        time.Time
	refreshAt      time.Time
	fetchGap       time.Duration
	afterRejection bool
	uses           sync.WaitGroup
}

func (u *relayUpstream) expired(now time.Time) bool {
	return !u.expires.IsZero() && !now.Before(u.expires)
}

type kubeconfigRelay struct {
	host   string
	caPEM  string
	secret string

	srv    *http.Server
	ctx    context.Context
	cancel context.CancelFunc
	closed sync.Once

	fetch        relayFetch
	fetchTimeout time.Duration
	now          func() time.Time

	mu        sync.Mutex
	up        *relayUpstream
	flight    chan struct{}
	lastFetch time.Time
	fetchErr  error
}

func releaseRelayUpstream(up *relayUpstream) {
	go func() {
		up.uses.Wait()
		k0rdent.UnregisterDiagnosticSecret(up.conn.Token)
	}()
}
