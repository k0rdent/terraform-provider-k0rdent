package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func startKubeconfigRelay(ctx context.Context, first kubeconfigConnection, fetch relayFetch, fetchTimeout time.Duration) (*kubeconfigRelay, error) {
	return startKubeconfigRelayAt(ctx, first, fetch, fetchTimeout, time.Now)
}

func startKubeconfigRelayAt(ctx context.Context, first kubeconfigConnection, fetch relayFetch, fetchTimeout time.Duration,
	now func() time.Time) (*kubeconfigRelay, error) {
	r := &kubeconfigRelay{fetch: fetch, fetchTimeout: fetchTimeout, now: now}
	up, err := r.newUpstream(first, nil, false)
	if err != nil {
		return nil, err
	}
	r.up = up

	caPEM, cert, err := relayCertificates()
	if err != nil {
		return nil, fmt.Errorf("could not make the relay's certificate: %w", err)
	}
	r.caPEM = caPEM
	secret := make([]byte, 32)
	if _, err = rand.Read(secret); err != nil {
		return nil, fmt.Errorf("could not make the relay's secret: %w", err)
	}
	r.secret = hex.EncodeToString(secret)

	// Exec, attach and port-forward need HTTP/1.1 upgrades.
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		return nil, fmt.Errorf("could not listen on the loopback address: %w", err)
	}
	r.host = "https://" + ln.Addr().String()
	r.ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))

	proxy := &httputil.ReverseProxy{
		Rewrite: func(*httputil.ProxyRequest) {
			// Rewrite suppresses forwarding headers. The transport sets the upstream URL and token.
		},
		Transport:     relayTransport{r},
		FlushInterval: -1,
		ErrorHandler:  r.proxyError,
		ErrorLog:      log.New(relayLogWriter{r}, "", 0),
	}
	r.srv = &http.Server{
		Handler:           r.guard(proxy),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return r.ctx },
		ErrorLog:          log.New(relayLogWriter{r}, "", 0),
	}
	go func() {
		if err := r.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			tflog.Warn(r.ctx, "kubeconfig relay stopped serving", map[string]any{nameError: redactDiagnosticText(err.Error())})
		}
	}()
	tflog.Debug(r.ctx, "kubeconfig relay started", map[string]any{"address": ln.Addr().String()})
	return r, nil
}

func (l relayLogWriter) Write(p []byte) (int, error) {
	tflog.Debug(l.r.ctx, "kubeconfig relay: "+strings.TrimSpace(string(p)))
	return len(p), nil
}

func relayCertificates() (string, tls.Certificate, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	ca := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "k0rdent kubeconfig relay CA"},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(7 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	leaf := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:   now.Add(-time.Minute),
		NotAfter:    now.Add(7 * 24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &key.PublicKey, caKey)
	if err != nil {
		return "", tls.Certificate{}, err
	}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	return caPEM, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: key}, nil
}

type relayRegistry struct {
	mu   sync.Mutex
	open map[string]*kubeconfigRelay
}

func (g *relayRegistry) add(r *kubeconfigRelay) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.open == nil {
		g.open = map[string]*kubeconfigRelay{}
	}
	g.open[id] = r
	return id, nil
}

func (g *relayRegistry) remove(id string) *kubeconfigRelay {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.open[id]
	delete(g.open, id)
	return r
}
