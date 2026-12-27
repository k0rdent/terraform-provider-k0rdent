package provider

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tlsconfig"
)

func (r *kubeconfigRelay) upstream(ctx context.Context, rejected *relayUpstream) (*relayUpstream, error) {
	refused := rejected != nil
	for {
		r.mu.Lock()
		if err := r.ctx.Err(); err != nil {
			r.mu.Unlock()
			return nil, err
		}
		up, now, flight := r.up, r.now(), r.flight
		mustRefresh := refused || up.expired(now)
		due := !up.refreshAt.IsZero() && !now.Before(up.refreshAt)
		var err error
		switch {
		case flight != nil && mustRefresh:
			r.mu.Unlock()
			select {
			case <-flight:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			continue
		case up.canReuse(rejected, flight != nil, due):
		case refused && up.afterRejection && now.Sub(up.fetched) < relayFreshFor:
			up, err = nil, errRelayRejected
		case now.Sub(r.lastFetch) < up.fetchGap:
			up, err = r.upstreamDuringFetchGap(up, mustRefresh, refused)
		default:
			done := make(chan struct{})
			r.flight = done
			r.mu.Unlock()
			go r.refresh(up, refused, done)
			continue
		}
		if err == nil {
			up.uses.Add(1)
		}
		r.mu.Unlock()
		return up, err
	}
}

func (u *relayUpstream) canReuse(rejected *relayUpstream, fetching, due bool) bool {
	return fetching || rejected != nil && rejected != u || rejected == nil && !due
}

// upstreamDuringFetchGap runs under the relay lock.
func (r *kubeconfigRelay) upstreamDuringFetchGap(up *relayUpstream, mustRefresh, refused bool) (*relayUpstream, error) {
	switch {
	case r.fetchErr != nil && mustRefresh:
		return nil, r.fetchErr
	case refused:
		return nil, errRelayRejected
	default:
		return up, nil
	}
}

// A shared fetch outlives the request that triggered it.
func (r *kubeconfigRelay) refresh(prev *relayUpstream, afterRejection bool, done chan struct{}) {
	why := "the token is due to expire"
	if afterRejection {
		why = "the cluster refused the token"
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.fetchTimeout)
	defer cancel()
	conn, err := r.fetch(ctx)
	var next *relayUpstream
	if err == nil {
		next, err = r.newUpstream(conn, prev, afterRejection)
	}

	r.mu.Lock()
	defer func() {
		r.flight, r.lastFetch = nil, r.now()
		close(done)
		r.mu.Unlock()
	}()
	if r.ctx.Err() != nil {
		if next != nil && next.transport != prev.transport {
			next.transport.CloseIdleConnections()
		}
		return
	}
	if err != nil {
		r.fetchErr = fmt.Errorf("the kubeconfig relay could not fetch a new kubeconfig, which it "+
			"needed because %s: %w", why, err)
		tflog.Warn(r.ctx, "kubeconfig relay could not fetch a new kubeconfig", map[string]any{
			nameReason: why,
			nameError:  redactDiagnosticText(err.Error()),
		})
		return
	}
	if next.transport != prev.transport {
		prev.transport.CloseIdleConnections()
	}
	k0rdent.RegisterDiagnosticSecret(next.conn.Token)
	r.up, r.fetchErr = next, nil
	releaseRelayUpstream(prev)
	tflog.Debug(r.ctx, "kubeconfig relay fetched a new kubeconfig", map[string]any{
		nameReason:   why,
		"expires_in": durationOrUnknown(next.expires, next.fetched),
	})
}

func durationOrUnknown(expires, from time.Time) string {
	if expires.IsZero() {
		return "unknown"
	}
	return expires.Sub(from).Round(time.Second).String()
}

func (r *kubeconfigRelay) newUpstream(conn kubeconfigConnection, prev *relayUpstream, afterRejection bool) (*relayUpstream, error) {
	if conn.Token == "" {
		return nil, errors.New("the kubeconfig carries no token")
	}
	u, err := url.Parse(conn.Host)
	if err != nil || u.Scheme != schemeHTTPS || u.Host == "" {
		return nil, errors.New("the kubeconfig's server is not an https URL")
	}
	up := &relayUpstream{conn: conn, url: u, fetched: r.now(), afterRejection: afterRejection, fetchGap: relayMaxFetchGap}
	if prev != nil && sameConnection(prev.conn, conn) {
		up.transport = prev.transport
	} else if up.transport, err = relayUpstreamTransport(conn); err != nil {
		return nil, err
	}
	if exp := tokenExpiry(conn.Token); exp.After(up.fetched) {
		up.expires = exp
		quarter := exp.Sub(up.fetched) / 4
		up.fetchGap = min(relayMaxFetchGap, quarter)
		up.refreshAt = exp.Add(-min(relayMaxMargin, quarter))
	}
	return up, nil
}

func sameConnection(a, b kubeconfigConnection) bool {
	a.Token, b.Token = "", ""
	return a == b
}

func relayUpstreamTransport(conn kubeconfigConnection) (*http.Transport, error) {
	cfg := tlsconfig.New(nil)
	cfg.ServerName = conn.TLSServerName
	if conn.ClusterCACertificate != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(conn.ClusterCACertificate)) {
			return nil, errors.New("the kubeconfig's certificate authority is not a PEM certificate")
		}
		cfg.RootCAs = pool
	}
	if conn.ClientCertificate != "" && conn.ClientKey != "" {
		pair, err := tls.X509KeyPair([]byte(conn.ClientCertificate), []byte(conn.ClientKey))
		if err != nil {
			return nil, errors.New("the kubeconfig's client certificate and key are not a PEM pair")
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	proxy := k0rdent.SkipProxyForLoopback(http.ProxyFromEnvironment)
	if conn.ProxyURL != "" {
		u, err := url.Parse(conn.ProxyURL)
		if err != nil || u.Host == "" || !slices.Contains([]string{"http", schemeHTTPS, "socks5", "socks5h"}, u.Scheme) {
			return nil, errors.New("the kubeconfig's proxy-url is not an http, https or socks5 URL")
		}
		proxy = http.ProxyURL(u)
	}
	return &http.Transport{
		Proxy:               proxy,
		TLSClientConfig:     cfg,
		TLSHandshakeTimeout: 10 * time.Second,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}, nil
}

// JWT expiry only schedules refresh. The upstream server authenticates the token.
func tokenExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return time.Time{}
	}
	var claims struct {
		Exp json.Number `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return time.Time{}
	}
	exp, err := claims.Exp.Float64()
	if err != nil || exp <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(exp), 0)
}
