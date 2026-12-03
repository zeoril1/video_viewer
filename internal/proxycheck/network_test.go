package proxycheck

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newNetworkTestManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(filepath.Join(t.TempDir(), "proxies.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}
func setNetworkTestConfig(t *testing.T, m *Manager, entries ...string) {
	t.Helper()
	if _, err := m.Replace(Config{Enabled: true, Static: entries}); err != nil {
		t.Fatal(err)
	}
}
func localConnectProxy(t *testing.T, origin string, secure bool, auth string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	count := new(atomic.Int32)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "example.com:443" || r.Header.Get("Proxy-Authorization") != auth {
			t.Errorf("invalid CONNECT or authentication")
			http.Error(w, "invalid test request", 400)
			return
		}
		count.Add(1)
		upstream, err := net.DialTimeout("tcp", origin, time.Second)
		if err != nil {
			http.Error(w, "test origin unavailable", 502)
			return
		}
		client, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		go func() { _, _ = io.Copy(client, upstream); client.Close(); upstream.Close() }()
		_, _ = io.Copy(upstream, buffer)
		client.Close()
		upstream.Close()
	})
	var proxy *httptest.Server
	if secure {
		proxy = httptest.NewTLSServer(handler)
	} else {
		proxy = httptest.NewServer(handler)
	}
	t.Cleanup(proxy.Close)
	return proxy, count
}
func trustNetworkCertificates(certificates ...*x509.Certificate) *tls.Config {
	roots := x509.NewCertPool()
	for _, certificate := range certificates {
		roots.AddCert(certificate)
	}
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
}
func TestManualHTTPAndHTTPSProxyCONNECTAndVerifiedRoundTrip(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprint(secure), func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS == nil || r.TLS.ServerName != "example.com" || r.Header.Get("Proxy-Authorization") != "" {
					t.Error("origin trust/SNI or proxy credential isolation broken")
				}
				_, _ = io.WriteString(w, "poster")
			}))
			defer origin.Close()
			proxy, count := localConnectProxy(t, origin.Listener.Addr().String(), secure, "Basic dXNlcjpwYXNz")
			m := newNetworkTestManager(t)
			scheme, endpoint := "http", "8.8.8.8:8080"
			if secure {
				scheme, endpoint = "https", "example.com:8443"
			}
			setNetworkTestConfig(t, m, scheme+"://user:pass@"+endpoint)
			m.tlsConfig = trustNetworkCertificates(origin.Certificate())
			if secure {
				m.tlsConfig.RootCAs.AddCert(proxy.Certificate())
			}
			m.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != endpoint {
					t.Errorf("direct origin dial attempted: %s", address)
					return nil, errors.New("unexpected endpoint")
				}
				return (&net.Dialer{}).DialContext(ctx, network, proxy.Listener.Addr().String())
			}
			request, _ := http.NewRequest(http.MethodGet, "https://example.com/image", nil)
			response, err := m.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(body) != "poster" || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 || count.Load() != 1 {
				t.Fatalf("real HTTPS through manual proxy failed: body=%q err=%v calls=%d", body, err, count.Load())
			}
			// DialContext must also implement CONNECT auth and detach cancellation
			// after returning an established tunnel.
			ctx, cancel := context.WithCancel(context.Background())
			connection, err := m.DialContext(ctx, "tcp", "example.com:443")
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			cancel()
			connection.Close()
			if count.Load() != 2 {
				t.Fatal("DialContext did not establish a second CONNECT")
			}
		})
	}
}
func TestManualRoundTripRetriesTransportFailureButNeverReplaysPOST(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			var firstRequests, secondRequests atomic.Int32
			firstOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				firstRequests.Add(1)
				_, _ = io.ReadAll(r.Body)
				connection, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					connection.Close()
				}
			}))
			defer firstOrigin.Close()
			secondOrigin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				secondRequests.Add(1)
				_, _ = io.WriteString(w, "recovered")
			}))
			defer secondOrigin.Close()
			firstProxy, firstConnects := localConnectProxy(t, firstOrigin.Listener.Addr().String(), false, "")
			secondProxy, secondConnects := localConnectProxy(t, secondOrigin.Listener.Addr().String(), false, "")
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, "8.8.8.8:8080", "1.1.1.1:8080")
			m.tlsConfig = trustNetworkCertificates(firstOrigin.Certificate(), secondOrigin.Certificate())
			m.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				var endpoint string
				switch address {
				case "8.8.8.8:8080":
					endpoint = firstProxy.Listener.Addr().String()
				case "1.1.1.1:8080":
					endpoint = secondProxy.Listener.Addr().String()
				default:
					t.Error("direct origin dial")
					return nil, errors.New("forbidden")
				}
				return (&net.Dialer{}).DialContext(ctx, network, endpoint)
			}
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader("synthetic request")
			}
			request, _ := http.NewRequest(method, "https://example.com/image", body)
			if method == http.MethodPost && request.GetBody == nil {
				t.Fatal("test requires replayable POST body")
			}
			response, err := m.RoundTrip(request)
			if method == http.MethodPost {
				if err == nil || response != nil || firstRequests.Load() != 1 || firstConnects.Load() != 1 || secondConnects.Load() != 0 || secondRequests.Load() != 0 {
					t.Fatalf("POST replayed: error=%v first=%d second=%d", err, firstRequests.Load(), secondRequests.Load())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(data) != "recovered" || firstRequests.Load() != 1 || secondRequests.Load() != 1 {
				t.Fatalf("GET transport failover failed: %q %v", data, err)
			}
		})
	}
}
func TestManualRoundTripRetriesFailedTLSBeforeOriginGET(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer origin.Close()
	good, _ := localConnectProxy(t, origin.Listener.Addr().String(), false, "")
	var badCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		connection, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = io.WriteString(connection, "HTTP/1.1 200 Connection Established\r\n\r\nnot-a-TLS-record")
		connection.Close()
	}))
	defer bad.Close()
	m := newNetworkTestManager(t)
	setNetworkTestConfig(t, m, "8.8.8.8:8080", "1.1.1.1:8080")
	m.tlsConfig = trustNetworkCertificates(origin.Certificate())
	m.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		endpoint := good.Listener.Addr().String()
		if address == "8.8.8.8:8080" {
			endpoint = bad.Listener.Addr().String()
		} else if address != "1.1.1.1:8080" {
			t.Error("direct origin dial")
		}
		return (&net.Dialer{}).DialContext(ctx, network, endpoint)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://example.com/image", http.NoBody)
	response, err := m.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(data) != "ok" || badCalls.Load() != 1 {
		t.Fatal("failed origin TLS did not select the next manual proxy")
	}
}
func TestManualResponseBodyOutlivesHeaderAttemptTimer(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		time.Sleep(120 * time.Millisecond)
		_, _ = io.WriteString(w, "delayed")
	}))
	defer origin.Close()
	proxy, _ := localConnectProxy(t, origin.Listener.Addr().String(), false, "")
	m := newNetworkTestManager(t)
	setNetworkTestConfig(t, m, "8.8.8.8:8080")
	m.attemptTimeout = 60 * time.Millisecond
	m.tlsConfig = trustNetworkCertificates(origin.Certificate())
	m.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, proxy.Listener.Addr().String())
	}
	request, _ := http.NewRequest(http.MethodGet, "https://example.com/image", nil)
	response, err := m.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(data) != "delayed" {
		t.Fatalf("header timer killed a healthy body: %q %v", data, err)
	}
}
func TestManualTunnelBufferedBytesAndBlockedCONNECTCancellation(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, "8.8.8.8:8080")
			serverDone := make(chan struct{})
			m.dial = func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer close(serverDone)
					defer server.Close()
					_, err := http.ReadRequest(bufio.NewReader(server))
					if err != nil {
						return
					}
					if blocked {
						_, _ = io.Copy(io.Discard, server)
						return
					}
					_, _ = io.WriteString(server, "HTTP/1.1 200 Connection Established\r\n\r\ntail")
				}()
				return client, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
			connection, err := m.DialContext(ctx, "tcp", "example.com:443")
			cancel()
			if blocked {
				if err == nil {
					connection.Close()
					t.Fatal("blocked CONNECT succeeded")
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(connection)
				connection.Close()
				if err != nil || string(data) != "tail" {
					t.Fatalf("buffered CONNECT data lost: %q %v", data, err)
				}
			}
			select {
			case <-serverDone:
			case <-time.After(time.Second):
				t.Fatal("proxy socket leaked")
			}
		})
	}
}
func TestManualPublicEndpointPinningAndDestinationGuards(t *testing.T) {
	var calls atomic.Int32
	_, err := dialResolvedPublic(context.Background(), "tcp", "443", []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, func(context.Context, string, string) (net.Conn, error) {
		calls.Add(1)
		return nil, errors.New("unexpected")
	})
	if err == nil || calls.Load() != 0 {
		t.Fatal("mixed DNS answers reached an endpoint")
	}
	_, _ = dialResolvedPublic(context.Background(), "tcp", "443", []netip.Addr{netip.MustParseAddr("8.8.8.8")}, func(_ context.Context, _, address string) (net.Conn, error) {
		if address != "8.8.8.8:443" {
			t.Fatal("unpinned host dial")
		}
		calls.Add(1)
		return nil, errors.New("injected")
	})
	m := newNetworkTestManager(t)
	setNetworkTestConfig(t, m, "http://user:secret@8.8.8.8:8080")
	m.dial = func(context.Context, string, string) (net.Conn, error) {
		calls.Add(1)
		return nil, errors.New("raw secret user:secret@8.8.8.8")
	}
	before := calls.Load()
	for _, target := range []string{"127.0.0.1:443", "[::1]:443", "router.local:443", "metadata.google.internal:80", "localhost:443"} {
		if _, err := m.DialContext(context.Background(), "tcp", target); err == nil {
			t.Fatal("private target accepted")
		}
	}
	if calls.Load() != before {
		t.Fatal("private target attempted a network connection")
	}
	_, err = m.DialContext(context.Background(), "tcp", "example.com:443")
	if err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "8.8.8.8") {
		t.Fatal("proxy credentials/endpoint escaped through error")
	}
}

func TestManualDeadlineDuringFirstAttemptStillAdvancesLongList(t *testing.T) {
	for _, roundTrip := range []bool{false, true} {
		t.Run(fmt.Sprint(roundTrip), func(t *testing.T) {
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, "8.8.8.8:8080", "1.1.1.1:8080", "9.9.9.9:8080", "8.8.4.4:8080")
			var calls atomic.Int32
			addresses := make(chan string, 8)
			m.dial = func(ctx context.Context, _, address string) (net.Conn, error) {
				addresses <- address
				if calls.Add(1) == 1 {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, errors.New("injected unavailable manual proxy")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			if roundTrip {
				request, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/image", nil)
				_, _ = m.RoundTrip(request)
			} else {
				_, _ = m.DialContext(ctx, "tcp", "example.com:443")
			}
			cancel()
			if first := <-addresses; first != "8.8.8.8:8080" {
				t.Fatal("first request did not respect manual order")
			}
			_, _ = m.DialContext(context.Background(), "tcp", "example.com:443")
			for _, want := range []string{"1.1.1.1:8080", "9.9.9.9:8080", "8.8.4.4:8080"} {
				select {
				case got := <-addresses:
					if got != want {
						t.Fatalf("expired attempt stalled manual-list progress: got %s want %s", got, want)
					}
				case <-time.After(time.Second):
					t.Fatal("later manual entries were never attempted")
				}
			}
		})
	}
}
