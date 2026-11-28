package proxycheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

func normalizedVLESS(t *testing.T) string {
	t.Helper()
	address, ok := normalizeProxy(testVLESSURI)
	if !ok {
		t.Fatal("synthetic VLESS profile was rejected")
	}
	return address
}

func TestVlessSubscriptionPlainBase64JSONAndStatusRedaction(t *testing.T) {
	canonical := normalizedVLESS(t)
	for _, body := range []string{
		testVLESSURI + "\n" + testVLESSURI + "\n",
		base64.StdEncoding.EncodeToString([]byte(testVLESSURI + "\n")),
		base64.RawStdEncoding.EncodeToString([]byte(testVLESSURI + "\n")),
		`{"items":["` + testVLESSURI + `"]}`,
	} {
		items := parseList([]byte(body))
		if len(items) != 1 || items[0] != canonical {
			t.Fatal("plain/base64/JSON subscription was not normalized and deduplicated")
		}
	}
	m := testManager(t)
	m.items[canonical] = Item{Address: canonical, CheckedAt: time.Now(), LatencyMS: 20, Source: "subscription"}
	status := m.Status()
	encoded, _ := json.Marshal(status)
	if len(status.Items) != 1 || status.Items[0].Protocol != "vless" || status.Items[0].Address != "vless://8.8.8.8:443" || status.Items[0].Name != "Test node" {
		t.Fatal("public node metadata was lost")
	}
	if strings.Contains(string(encoded), "11111111-1111") || strings.Contains(string(encoded), "sni=") {
		t.Fatal("available items disclose VLESS credentials or transport parameters")
	}
	if runtime := m.orderedItems(); len(runtime) != 1 || runtime[0].Address != canonical {
		t.Fatal("runtime used the redacted display address instead of the full internal profile")
	}
}

func TestVlessCheckerHTTPAndConnectUseSelectedOutbound(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer origin.Close()
	m := testManager(t)
	m.vless.Close()
	canonical := normalizedVLESS(t)
	fake := &testVlessNetwork{dial: func(ctx context.Context, raw, network, address string) (net.Conn, error) {
		if raw != canonical || address != "example.com:443" {
			t.Error("checker/runtime did not use the original node and destination")
		}
		return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
	}}
	m.vless = fake
	m.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("VLESS traffic attempted a direct HTTP-proxy connection")
		return nil, errors.New("unexpected direct dial")
	}
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	m.tlsConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	m.targets = []probeTarget{{url: "https://example.com/", status: 204}}
	if latency, err := m.checkProxy(context.Background(), canonical); err != nil || latency < 1 {
		t.Fatalf("VLESS HTTPS checker: %v", err)
	}
	m.items[canonical] = Item{Address: canonical, CheckedAt: time.Now(), LatencyMS: 5}
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	response, err := m.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 204 {
		t.Fatal("HTTP transport did not reach the selected VLESS destination")
	}
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := m.DialContext(ctx, "tcp", "example.com:443")
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	secured := tls.Client(conn, &tls.Config{RootCAs: m.tlsConfig.RootCAs, ServerName: "example.com", MinVersion: tls.VersionTLS12})
	defer secured.Close()
	if err := secured.Handshake(); err != nil {
		t.Fatal(err)
	}
	io.WriteString(secured, "GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	buffer := make([]byte, 256)
	n, err := secured.Read(buffer)
	if err != nil || !strings.Contains(string(buffer[:n]), "204") || fake.calls.Load() < 3 {
		t.Fatal("CONNECT did not carry HTTPS through the selected node")
	}
}

func TestVlessCapacityDoesNotBanHealthyNodeAndFailureNeverDialsDirect(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(map[bool]string{true: "busy", false: "broken"}[busy], func(t *testing.T) {
			m := testManager(t)
			m.vless.Close()
			canonical := normalizedVLESS(t)
			m.items[canonical] = Item{Address: canonical, CheckedAt: time.Now(), LatencyMS: 20}
			m.vless = &testVlessNetwork{dial: func(context.Context, string, string, string) (net.Conn, error) {
				if busy {
					return nil, vless.ErrBusy
				}
				return nil, errors.New("node unavailable")
			}}
			m.dial = func(context.Context, string, string) (net.Conn, error) {
				t.Error("failed VLESS request leaked onto a direct connection")
				return nil, errors.New("unexpected direct dial")
			}
			req, _ := http.NewRequest("GET", "https://example.com/", nil)
			if _, err := m.RoundTrip(req); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("unexpected fallback error: %v", err)
			}
			if got := m.Status().Available; busy && got != 1 || !busy && got != 0 {
				t.Fatalf("incorrect health after capacity/failure: available=%d", got)
			}
			if busy {
				if _, err := m.checkProxy(context.Background(), canonical); !errors.Is(err, vless.ErrBusy) {
					t.Fatal("checker converted capacity pressure into a dead node")
				}
			}
		})
	}
}
