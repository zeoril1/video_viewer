package proxycheck

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/zeoril1/video_viewer/internal/vless"
)

const testVLESSURI = "vless://11111111-1111-4111-8111-111111111111@8.8.8.8:443?encryption=none&security=tls&sni=example.com&type=ws&host=example.com&path=%2Fedge#Test%20node"

type testVlessNetwork struct {
	dial  func(context.Context, string, string, string) (net.Conn, error)
	calls atomic.Int32
}

func (v *testVlessNetwork) DialContext(ctx context.Context, raw, network, address string) (net.Conn, error) {
	v.calls.Add(1)
	return v.dial(ctx, raw, network, address)
}

func (*testVlessNetwork) Close() {}

func TestManualVlessCarriesHTTPRequestsAndTunnels(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	m := testManager(t)
	m.vless.Close()
	canonical, ok := normalizeProxy(testVLESSURI)
	if !ok {
		t.Fatal("synthetic VLESS profile was rejected")
	}
	fake := &testVlessNetwork{dial: func(ctx context.Context, raw, network, address string) (net.Conn, error) {
		if raw != canonical || address != "example.com:443" {
			t.Error("request did not use the full manual VLESS profile and original destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
	}}
	m.vless = fake
	m.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("VLESS traffic attempted a non-VLESS connection")
		return nil, errors.New("unexpected connection")
	}
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	m.tlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if _, err := m.Replace(Config{Enabled: true, Static: []string{testVLESSURI}}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := m.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("request through VLESS got HTTP %d", response.StatusCode)
	}
	conn, err := m.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	secured := tls.Client(conn, &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS12})
	defer secured.Close()
	if _, err := io.WriteString(secured, "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	response, err = http.ReadResponse(bufio.NewReader(secured), req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent || fake.calls.Load() != 2 {
		t.Fatalf("VLESS tunnel did not carry HTTPS: HTTP %d, dials %d", response.StatusCode, fake.calls.Load())
	}
}

func TestFailedVlessNodeStaysConfiguredAndDoesNotDialDirect(t *testing.T) {
	for _, cause := range []error{vless.ErrBusy, errors.New("node unavailable")} {
		t.Run(cause.Error(), func(t *testing.T) {
			m := testManager(t)
			m.vless.Close()
			fake := &testVlessNetwork{dial: func(context.Context, string, string, string) (net.Conn, error) {
				return nil, cause
			}}
			m.vless = fake
			m.dial = func(context.Context, string, string) (net.Conn, error) {
				t.Error("failed VLESS request opened a direct connection")
				return nil, errors.New("unexpected connection")
			}
			if _, err := m.Replace(Config{Enabled: true, Static: []string{testVLESSURI}}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := m.RoundTrip(req); !errors.Is(err, ErrUnavailable) {
					t.Fatalf("failed VLESS route returned %v", err)
				}
			}
			if m.Status().Configured != 1 || fake.calls.Load() != 2 {
				t.Fatal("a failed request removed a manually configured VLESS route")
			}
		})
	}
}
