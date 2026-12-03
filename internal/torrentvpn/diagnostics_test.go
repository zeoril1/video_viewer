package torrentvpn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"image"
	"image/png"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type diagnosticTestTunnel struct {
	lookup     func(context.Context, string) ([]string, error)
	dial       func(context.Context, string, string) (net.Conn, error)
	stats      WireGuardDiagnostics
	roundTrips atomic.Int32
	closed     atomic.Bool
}

func (t *diagnosticTestTunnel) LookupContextHost(ctx context.Context, host string) ([]string, error) {
	return t.lookup(ctx, host)
}
func (t *diagnosticTestTunnel) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return t.dial(ctx, network, address)
}
func (t *diagnosticTestTunnel) RoundTrip(*http.Request) (*http.Response, error) {
	t.roundTrips.Add(1)
	return nil, errors.New("diagnostics must not use normal transports or fallbacks")
}
func (t *diagnosticTestTunnel) WireGuardDiagnostics() WireGuardDiagnostics { return t.stats }
func (t *diagnosticTestTunnel) Close()                                     { t.closed.Store(true) }

func newDiagnosticTestManager(t *testing.T, tunnel networkTunnel) *Manager {
	t.Helper()
	m := newManager(filepath.Join(t.TempDir(), "wg0.conf"), func(tunnelConfig) (networkTunnel, error) { return tunnel, nil })
	t.Cleanup(m.Close)
	if _, err := m.Replace("diagnostic.conf", testConfig()); err != nil {
		t.Fatal(err)
	}
	return m
}

func diagnosticTestCertificate(t *testing.T, additionalNames ...string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: diagnosticHost}, DNSNames: append([]string{diagnosticHost}, additionalNames...), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return certificate, roots
}

func diagnosticPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func localDiagnosticNetwork(t *testing.T, handler http.Handler) (*diagnosticTestTunnel, *x509.CertPool) {
	t.Helper()
	certificate, roots := diagnosticTestCertificate(t)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	network := &diagnosticTestTunnel{
		lookup: func(_ context.Context, host string) ([]string, error) {
			if host != diagnosticHost {
				t.Errorf("nonfixed DNS target %s", host)
			}
			return []string{"203.0.113.19"}, nil
		},
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if network != "tcp" || address != "203.0.113.19:443" {
				t.Errorf("nonfixed TCP target %s %s", network, address)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	return network, roots
}

func assertCheckSteps(t *testing.T, result VPNCheckResult, want ...string) {
	t.Helper()
	if len(result.Steps) != 4 {
		t.Fatalf("steps=%v", result.Steps)
	}
	for i, status := range want {
		if result.Steps[i].Status != status {
			t.Fatalf("step %s status %s want %s; message %s", result.Steps[i].ID, result.Steps[i].Status, status, result.Message)
		}
	}
}

func TestVPNCheckVerifiedTLSImageAndSanitizedStats(t *testing.T) {
	imageBytes := diagnosticPNG(t)
	var requests atomic.Int32
	network, roots := localDiagnosticNetwork(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Host != diagnosticHost || r.URL.Path != diagnosticImagePath || r.URL.RawQuery != "" || r.TLS.ServerName != diagnosticHost {
			t.Errorf("request changed its fixed HTTPS target")
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(imageBytes)
	}))
	stamp := time.Now().UTC().Add(-time.Minute)
	network.stats = WireGuardDiagnostics{Available: true, LastHandshakeAt: &stamp, RXBytes: 123, TXBytes: 456}
	m := newDiagnosticTestManager(t, network)
	options := defaultDiagnosticOptions()
	options.roots = roots
	result, err := m.check(context.Background(), options)
	if err != nil || !result.OK {
		t.Fatalf("check failed %s %v", result.Message, err)
	}
	assertCheckSteps(t, result, "ok", "ok", "ok", "ok")
	if result.ConfigUpdatedAt != m.Status().UpdatedAt || result.CheckedAt.IsZero() || requests.Load() != 1 || network.roundTrips.Load() != 0 || !result.WireGuard.Available || result.WireGuard.RXBytes != 123 {
		t.Fatalf("unexpected result %#v", result)
	}
	data, _ := json.Marshal(result)
	for _, secret := range []string{"PrivateKey", "YWFh", "203.0.113.19", "endpoint", "public_key"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("diagnostics disclosed %s", secret)
		}
	}
}

func TestVPNCheckStageFailuresAreSanitized(t *testing.T) {
	for _, stage := range []string{"dns", "tcp", "tls"} {
		t.Run(stage, func(t *testing.T) {
			network := &diagnosticTestTunnel{lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.19"}, nil }, dial: func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("secret endpoint=private-address PrivateKey=never-output")
			}}
			if stage == "dns" {
				network.lookup = func(context.Context, string) ([]string, error) {
					return nil, errors.New("secret DNS private-key endpoint")
				}
			}
			if stage == "tls" {
				server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				defer server.Close()
				network.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
				}
			}
			m := newDiagnosticTestManager(t, network)
			result, err := m.Check(context.Background())
			if err != nil || result.OK {
				t.Fatal("failed stage reported healthy", err)
			}
			want := []string{"error", "skipped", "skipped", "skipped"}
			if stage == "tcp" {
				want = []string{"ok", "error", "skipped", "skipped"}
			}
			if stage == "tls" {
				want = []string{"ok", "ok", "error", "skipped"}
			}
			assertCheckSteps(t, result, want...)
			if stage == "tls" && result.Steps[2].Comparison != nil {
				t.Fatal("certificate verification failure triggered TLS retry")
			}
			data, _ := json.Marshal(result)
			if strings.Contains(string(data), "secret") || strings.Contains(string(data), "private-key") || strings.Contains(string(data), "endpoint=") {
				t.Fatal("raw stage error leaked")
			}
		})
	}
}

func TestVPNCheckHTTPImageLimitsAndCompleteRead(t *testing.T) {
	valid := diagnosticPNG(t)
	for _, kind := range []string{"status", "html", "truncated_image", "truncated_transfer", "oversized", "oversized_headers", "body_timeout"} {
		t.Run(kind, func(t *testing.T) {
			network, roots := localDiagnosticNetwork(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "status":
					w.WriteHeader(403)
				case "html":
					w.Header().Set("Content-Type", "text/html")
					_, _ = io.WriteString(w, "<html>not a poster</html>")
				case "truncated_image":
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(valid[:16])
				case "truncated_transfer":
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("Content-Length", "999")
					_, _ = w.Write(valid)
				case "oversized":
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(append(valid, make([]byte, diagnosticMaxImageBytes)...))
				case "oversized_headers":
					w.Header().Set("X-Oversized", strings.Repeat("x", diagnosticMaxImageBytes+(40<<10)))
					_, _ = w.Write(valid)
				case "body_timeout":
					w.Header().Set("Content-Type", "image/png")
					w.Header().Set("Content-Length", "999")
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				}
			}))
			m := newDiagnosticTestManager(t, network)
			options := defaultDiagnosticOptions()
			options.roots = roots
			options.http = 100 * time.Millisecond
			result, err := m.check(context.Background(), options)
			if err != nil || result.OK {
				t.Fatalf("invalid HTTP response accepted kind=%s err=%v", kind, err)
			}
			assertCheckSteps(t, result, "ok", "ok", "ok", "error")
		})
	}
}

func TestVPNCheckSharesDNSAndTCPBudgetAndKeepsAddressOrder(t *testing.T) {
	var seen []string
	network := &diagnosticTestTunnel{lookup: func(context.Context, string) ([]string, error) { return []string{"2001:db8::1", "203.0.113.19"}, nil }, dial: func(ctx context.Context, _, address string) (net.Conn, error) {
		seen = append(seen, address)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	m := newDiagnosticTestManager(t, network)
	options := defaultDiagnosticOptions()
	options.connect = 50 * time.Millisecond
	started := time.Now()
	result, err := m.check(context.Background(), options)
	if err != nil || result.OK || time.Since(started) > time.Second || len(seen) != 1 || seen[0] != "[2001:db8::1]:443" {
		t.Fatalf("connection order/budget changed: %v %v", seen, err)
	}
	assertCheckSteps(t, result, "ok", "error", "skipped", "skipped")
	network.lookup = func(ctx context.Context, _ string) ([]string, error) { <-ctx.Done(); return nil, ctx.Err() }
	network.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("TCP ran after DNS exhausted its budget")
		return nil, nil
	}
	result, _ = m.check(context.Background(), options)
	assertCheckSteps(t, result, "error", "skipped", "skipped", "skipped")
}

func TestVPNCheckDetectsTLSBlackholeAndClosesSocket(t *testing.T) {
	peerDone := make(chan struct{}, 2)
	var dials atomic.Int32
	network := &diagnosticTestTunnel{lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.19"}, nil }, dial: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		client, peer := net.Pipe()
		go func() {
			defer func() { peerDone <- struct{}{} }()
			defer peer.Close()
			_, _ = io.Copy(io.Discard, peer)
		}()
		return client, nil
	}}
	m := newDiagnosticTestManager(t, network)
	options := defaultDiagnosticOptions()
	options.tls = 50 * time.Millisecond
	started := time.Now()
	result, err := m.check(context.Background(), options)
	if err != nil || result.OK || time.Since(started) > time.Second {
		t.Fatalf("TLS blackhole was not bounded: %s %v", result.Message, err)
	}
	assertCheckSteps(t, result, "ok", "ok", "error", "skipped")
	if dials.Load() != 2 || result.Steps[2].Comparison == nil || result.Steps[2].Comparison.Status != "error" {
		t.Fatal("silent TLS did not perform the bounded comparison")
	}
	for i := int32(0); i < dials.Load(); i++ {
		select {
		case <-peerDone:
		case <-time.After(time.Second):
			t.Fatal("TLS timeout leaked its socket")
		}
	}
}

func TestVPNCheckConcurrencyReplaceAndClose(t *testing.T) {
	for _, action := range []string{"replace", "close"} {
		t.Run(action, func(t *testing.T) {
			entered := make(chan struct{})
			exited := make(chan struct{})
			network := &diagnosticTestTunnel{lookup: func(ctx context.Context, _ string) ([]string, error) {
				close(entered)
				<-ctx.Done()
				close(exited)
				return nil, ctx.Err()
			}}
			m := newDiagnosticTestManager(t, network)
			oldStamp := m.Status().UpdatedAt
			resultCh := make(chan VPNCheckResult, 1)
			go func() { result, _ := m.Check(context.Background()); resultCh <- result }()
			<-entered
			if _, err := m.Check(context.Background()); !errors.Is(err, ErrCheckBusy) {
				t.Fatalf("parallel check not rejected: %v", err)
			}
			if action == "replace" {
				if _, err := m.Replace("new.conf", testConfig()); err != nil {
					t.Fatal(err)
				}
			} else {
				m.Close()
			}
			select {
			case <-exited:
			case <-time.After(time.Second):
				t.Fatal("check cancellation did not unblock DNS")
			}
			select {
			case result := <-resultCh:
				if result.OK || result.ConfigUpdatedAt != oldStamp {
					t.Fatal("check result described the wrong config")
				}
				if action == "replace" && !strings.Contains(result.Message, "изменился") {
					t.Fatal("replacement not reported")
				}
			case <-time.After(time.Second):
				t.Fatal("check did not finish")
			}
			if action == "close" {
				result, err := m.Check(context.Background())
				if err != nil || result.OK {
					t.Fatal("closed check restarted work")
				}
			}
		})
	}
}

func TestWireGuardDiagnosticsWhitelist(t *testing.T) {
	stats := parseWireGuardDiagnostics("private_key=secret\npublic_key=peer-secret\nendpoint=secret-host:1234\npreshared_key=secret\nlast_handshake_time_sec=1700000000\nlast_handshake_time_nsec=123\nrx_bytes=42\ntx_bytes=84\nunknown=secret\n")
	data, _ := json.Marshal(stats)
	if !stats.Available || stats.RXBytes != 42 || stats.TXBytes != 84 || stats.LastHandshakeAt == nil || stats.LastHandshakeAt.Unix() != 1700000000 || strings.Contains(string(data), "secret") {
		t.Fatal("IPC whitelist failed")
	}
	invalid := parseWireGuardDiagnostics("private_key=secret\nrx_bytes=-1\ntx_bytes=invalid\nlast_handshake_time_sec=-1\nlast_handshake_time_nsec=999999999999\n")
	if invalid.Available || invalid.LastHandshakeAt != nil {
		t.Fatal("invalid IPC metrics were accepted")
	}
}

func TestVPNCheckAPIAuthOriginInputAndBusy(t *testing.T) {
	auth := authServer(t)
	network := &diagnosticTestTunnel{lookup: func(context.Context, string) ([]string, error) { return nil, errors.New("diagnostic DNS unavailable") }}
	m := newDiagnosticTestManager(t, network)
	handler := NewControlHandler(m, auth.URL)
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://kino.test/api/admin/vpn/check", nil)
		r.Header.Set("Origin", "http://kino.test")
		r.AddCookie(&http.Cookie{Name: "video_viewer_session", Value: "admin"})
		return r
	}
	for _, kind := range []string{"anonymous", "user", "origin", "cross_site", "query", "body", "valid"} {
		r := request()
		want := 200
		switch kind {
		case "anonymous":
			r.Header.Del("Cookie")
			want = 401
		case "user":
			r.Header.Set("Cookie", "video_viewer_session=user")
			want = 403
		case "origin":
			r.Header.Set("Origin", "https://other.test")
			want = 403
		case "cross_site":
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			want = 403
		case "query":
			r.URL.RawQuery = "url=https://localhost/"
			want = 400
		case "body":
			r.Body = io.NopCloser(strings.NewReader("{}"))
			r.ContentLength = 2
			want = 400
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s status=%d want=%d", kind, w.Code, want)
		}
	}
	entered := make(chan struct{})
	network.lookup = func(ctx context.Context, _ string) ([]string, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _, _ = m.Check(ctx); close(done) }()
	<-entered
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, request())
	if w.Code != 429 {
		t.Fatal("busy API check was not rejected")
	}
	cancel()
	<-done
	unconfigured := newManager(filepath.Join(t.TempDir(), "wg0.conf"), func(tunnelConfig) (networkTunnel, error) { t.Fatal("missing config opened a network"); return nil, nil })
	defer unconfigured.Close()
	result, err := unconfigured.Check(context.Background())
	if err != nil || result.OK || result.WireGuard.Available {
		t.Fatal("missing config reported healthy")
	}
	assertCheckSteps(t, result, "skipped", "skipped", "skipped", "skipped")
}
