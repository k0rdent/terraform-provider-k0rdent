package provider

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/tlsconfig"
)

func startKubeconfigRelayAt(ctx context.Context, first kubeconfigConnection, fetch relayFetch, fetchTimeout time.Duration,
	now func() time.Time) (*kubeconfigRelay, error) {
	r := &kubeconfigRelay{fetch: fetch, fetchTimeout: fetchTimeout, now: now}
	up, err := r.newUpstream(first, nil, false)
	if err != nil {
		return nil, err
	}
	r.up = up
	k0rdent.RegisterDiagnosticSecret(up.conn.Token)

	caPEM, cert, err := relayCertificates()
	if err != nil {
		k0rdent.UnregisterDiagnosticSecret(up.conn.Token)
		return nil, fmt.Errorf("could not make the relay's certificate: %w", err)
	}
	r.caPEM = caPEM
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // crypto/rand.Read never returns an error.
	r.secret = hex.EncodeToString(secret)
	k0rdent.RegisterDiagnosticSecret(r.secret)

	// Exec, attach and port-forward need HTTP/1.1 upgrades.
	cfg := tlsconfig.New(nil)
	cfg.Certificates = []tls.Certificate{cert}
	cfg.NextProtos = []string{"http/1.1"}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		k0rdent.UnregisterDiagnosticSecret(up.conn.Token)
		k0rdent.UnregisterDiagnosticSecret(r.secret)
		return nil, fmt.Errorf("could not listen on the loopback address: %w", err)
	}
	r.host = "https://" + ln.Addr().String()
	r.ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))

	proxy := &httputil.ReverseProxy{
		Rewrite: func(*httputil.ProxyRequest) {
			// Rewrite suppresses forwarding headers. The transport sets the upstream URL and token.
		},
		Transport:     r,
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

func (r *kubeconfigRelay) close() {
	r.closed.Do(func() {
		r.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := r.srv.Shutdown(ctx); err != nil {
			_ = r.srv.Close()
		}

		// A refresh can outlive the handler that triggered it. Let it finish
		// observing response headers before the closing RPC drains notices.
		r.mu.Lock()
		flight := r.flight
		r.mu.Unlock()
		if flight != nil {
			select {
			case <-flight:
			case <-ctx.Done():
			}
		}
		r.mu.Lock()
		up := r.up
		r.mu.Unlock()
		up.transport.CloseIdleConnections()
		tflog.Debug(r.ctx, "kubeconfig relay closed")
		releaseRelayUpstream(up)
		k0rdent.UnregisterDiagnosticSecret(r.secret)
	})
}

func (r *kubeconfigRelay) guard(next http.Handler) http.Handler {
	want := []byte("Bearer " + r.secret)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), want) != 1 {
			writeRelayStatus(w, http.StatusUnauthorized, "Unauthorized",
				"the kubeconfig relay accepts only the token it was opened with")
			return
		}
		if req.Body != nil && req.Body != http.NoBody {
			body, err := io.ReadAll(io.LimitReader(req.Body, relayBodyLimit+1))
			if err != nil {
				writeRelayStatus(w, http.StatusBadRequest, "BadRequest", "the kubeconfig relay could not read the request body")
				return
			}
			if len(body) <= relayBodyLimit {
				req.Body = io.NopCloser(bytes.NewReader(body))
				req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
				req.ContentLength = int64(len(body))
			} else {
				req.Body = struct {
					io.Reader
					io.Closer
				}{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
				req.GetBody = nil
			}
		}
		next.ServeHTTP(w, req)
	})
}

func (r *kubeconfigRelay) RoundTrip(out *http.Request) (*http.Response, error) {
	ctx := out.Context()
	up, err := r.upstream(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer up.uses.Done()
	resp, err := r.send(out, up)
	if err != nil || !tokenRefused(out, resp) {
		return resp, err
	}
	if out.Body != nil && out.Body != http.NoBody && out.GetBody == nil {
		return resp, nil
	}
	next, err := r.upstream(ctx, up)
	switch {
	case errors.Is(err, errRelayRejected):
		return resp, nil
	case err != nil:
		_ = resp.Body.Close()
		return nil, err
	}
	defer next.uses.Done()
	if next.conn.Token == up.conn.Token {
		return resp, nil
	}
	_ = resp.Body.Close()
	return r.send(out, next)
}

func (r *kubeconfigRelay) send(out *http.Request, up *relayUpstream) (*http.Response, error) {
	req := out.Clone(out.Context())
	if out.GetBody != nil {
		body, err := out.GetBody()
		if err != nil {
			return nil, err
		}
		req.Body = body
	}
	(&httputil.ProxyRequest{Out: req}).SetURL(up.url)
	req.Header.Set("Authorization", "Bearer "+up.conn.Token)
	return up.transport.RoundTrip(req)
}

func (r *kubeconfigRelay) proxyError(w http.ResponseWriter, req *http.Request, err error) {
	if r.ctx.Err() != nil {
		writeRelayStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable",
			"the kubeconfig relay has closed, because Terraform has finished with this kubeconfig")
		return
	}
	tflog.Warn(r.ctx, "kubeconfig relay could not complete a request", map[string]any{
		nameMethod: req.Method,
		"path":     redactDiagnosticText(req.URL.Path),
		nameError:  redactDiagnosticText(err.Error()),
	})
	writeRelayStatus(w, http.StatusBadGateway, "BadGateway", redactDiagnosticText(err.Error()))
}

func writeRelayStatus(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"kind":       "Status",
		"apiVersion": "v1",
		"metadata":   map[string]any{},
		nameStatus:   "Failure",
		"message":    message,
		nameReason:   reason,
		"code":       code,
	}); err != nil {
		return
	}
}

type relayLogWriter struct{ r *kubeconfigRelay }

func (l relayLogWriter) Write(p []byte) (int, error) {
	tflog.Debug(l.r.ctx, "kubeconfig relay: "+redactDiagnosticText(strings.TrimSpace(string(p))))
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

type relayRegistryKey struct{}

func (g *relayRegistry) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, relayRegistryKey{}, g)
}

func (g *relayRegistry) add(ctx context.Context, r *kubeconfigRelay) (string, error) {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	id := hex.EncodeToString(b)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if g.open == nil {
		g.open = map[string]*kubeconfigRelay{}
	}
	g.open[id] = r
	return id, nil
}

func (g *relayRegistry) close(id string) {
	g.mu.Lock()
	r := g.open[id]
	g.mu.Unlock()
	if r == nil {
		return
	}
	// A second close of the same relay finds it here and waits for the first.
	r.close()
	g.mu.Lock()
	delete(g.open, id)
	g.mu.Unlock()
}
