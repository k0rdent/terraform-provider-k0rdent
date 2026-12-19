package provider

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestProviderTLSClients(t *testing.T) {
	for _, tc := range []struct {
		name      string
		bits      int
		suite     uint16
		wantError string
	}{
		{name: "CBC", bits: 2048, suite: tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA, wantError: "tls: handshake failure"},
		{name: "RSA1024", bits: 1024, suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, wantError: "RSA key is 1024 bits"},
		{name: "RSA2048", bits: 2048, suite: tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256},
		{name: "ECDSAP224", suite: tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256, wantError: "ECDSA key is 224 bits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := testTLSKey(t, tc.bits)
			cluster := newRelayClusterTLS(t, &tls.Config{
				MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
				Certificates: []tls.Certificate{testTLSLeaf(t, key)}, CipherSuites: []uint16{tc.suite},
			})
			const token = "tls-test-token"
			cluster.allow(token)

			t.Run("platform", func(t *testing.T) {
				checkPlatformTLS(t, NewPlatformTransport(), cluster, token, tc.wantError)
			})
			t.Run("platformFallback", func(t *testing.T) {
				checkPlatformTLS(t, fallbackPlatformTransport(), cluster, token, tc.wantError)
			})
			t.Run("relayUpstream", func(t *testing.T) {
				checkRelayUpstreamTLS(t, cluster, token, tc.wantError)
			})
		})
	}
}

func checkPlatformTLS(t *testing.T, transport *http.Transport, cluster *relayCluster, token, wantError string) {
	t.Helper()
	t.Cleanup(transport.CloseIdleConnections)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.RootCAs = x509.NewCertPool()
	transport.TLSClientConfig.RootCAs.AddCert(cluster.server.Certificate())
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cluster.server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		if wantError == "" || !strings.Contains(err.Error(), wantError) {
			t.Errorf("TLS request returned %v, want %q", err, wantError)
		}
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if wantError != "" || resp.StatusCode != http.StatusOK {
		t.Errorf("TLS request returned HTTP %d, want success or TLS error %q", resp.StatusCode, wantError)
	}
}

func checkRelayUpstreamTLS(t *testing.T, cluster *relayCluster, token, wantError string) {
	t.Helper()
	r := startTestRelay(t, cluster, token, &relayFetcher{}, &relayClock{t: time.Now()})
	client := relayClient(t, r)
	t.Cleanup(client.CloseIdleConnections)
	status, body := relayDo(t, client, http.MethodGet, r.host, "Bearer "+r.secret, "")
	wantStatus := http.StatusOK
	if wantError != "" {
		wantStatus = http.StatusBadGateway
	}
	if status != wantStatus || !strings.Contains(body, wantError) {
		t.Errorf("relay returned %d %s, want status %d and %q", status, body, wantStatus, wantError)
	}
}

func testTLSKey(t *testing.T, rsaBits int) crypto.Signer {
	t.Helper()
	if rsaBits != 0 {
		key, err := rsa.GenerateKey(rand.Reader, rsaBits)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	key, err := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func testTLSLeaf(t *testing.T, key crypto.Signer) tls.Certificate {
	t.Helper()
	now := time.Now()
	leaf := &x509.Certificate{
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:    x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestRelayTLSListener(t *testing.T) {
	cluster := newRelayCluster(t)
	r := startTestRelay(t, cluster, "tls-test-token", &relayFetcher{}, &relayClock{t: time.Now()})
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM([]byte(r.caPEM)) {
		t.Fatal("the relay's CA is not PEM")
	}
	for _, tc := range []struct {
		suite     uint16
		wantError string
	}{
		{suite: tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA, wantError: "tls: handshake failure"},
		{suite: tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA, wantError: "tls: handshake failure"},
		{suite: tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
	} {
		t.Run(tls.CipherSuiteName(tc.suite), func(t *testing.T) {
			config := &tls.Config{
				RootCAs: pool, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
				CipherSuites: []uint16{tc.suite},
			}
			dialer := &net.Dialer{Timeout: 5 * time.Second}
			conn, err := tls.DialWithDialer(dialer, "tcp", strings.TrimPrefix(r.host, "https://"), config)
			if err != nil {
				if tc.wantError == "" || !strings.Contains(err.Error(), tc.wantError) {
					t.Errorf("relay TLS handshake returned %v, want %q", err, tc.wantError)
				}
				return
			}
			defer func() { _ = conn.Close() }()
			if tc.wantError != "" {
				t.Errorf("relay negotiated %s, want %q", tls.CipherSuiteName(conn.ConnectionState().CipherSuite), tc.wantError)
			}
		})
	}
}
