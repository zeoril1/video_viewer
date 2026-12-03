package torrentvpn

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeoril1/video_viewer/internal/httpx"
)

type posterTestNetwork struct {
	fakeTunnel
	transport http.RoundTripper
}

func (n *posterTestNetwork) RoundTrip(r *http.Request) (*http.Response, error) {
	return n.transport.RoundTrip(r)
}

type posterTestRoundTripper func(*http.Request) (*http.Response, error)

func (f posterTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInternalPosterRetriesAfterVPNConnectButTLSStalls(t *testing.T) {
	image := diagnosticPNG(t)
	certificate, roots := diagnosticTestCertificate(t)
	peerDone := make(chan int64, 1)
	var primaryConnections atomic.Int32
	primary := &posterTestNetwork{transport: &http.Transport{TLSHandshakeTimeout: 500 * time.Millisecond, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" || target != diagnosticHost+":443" {
			t.Errorf("unexpected VPN dial %s %s", network, target)
		}
		primaryConnections.Add(1)
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			n, _ := io.Copy(io.Discard, peer) // TCP succeeds, TLS never responds.
			peerDone <- n
		}()
		return client, nil
	}}}
	var fetched atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != diagnosticHost || r.Host != diagnosticHost || r.URL.Path != diagnosticImagePath ||
			r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected poster request or leaked client headers")
		}
		fetched.Add(1)
		_, _ = w.Write(image)
	}))
	origin.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	origin.StartTLS()
	defer origin.Close()
	reserveTransport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, origin.Listener.Addr().String())
		},
	}
	defer reserveTransport.CloseIdleConnections()
	reserve := &posterTestNetwork{transport: reserveTransport}
	m := newManager(filepath.Join(t.TempDir(), "wg0.conf"), func(tunnelConfig) (networkTunnel, error) { return primary, nil })
	defer m.Close()
	if _, err := m.Replace("test.conf", testConfig()); err != nil {
		t.Fatal(err)
	}
	router := newFallbackRouter(m, reserve)
	router.primaryTimeout = 100 * time.Millisecond
	handler := NewControlHandler(m, "", ProxyControlOptions{Router: router})
	r := httptest.NewRequest(http.MethodGet, httpx.PosterFetchPath+"?url="+url.QueryEscape("https://"+diagnosticHost+diagnosticImagePath), nil)
	r.Header.Set("Cookie", "secret")
	r.Header.Set("Authorization", "Bearer secret")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusOK || w.Body.String() != string(image) || primaryConnections.Load() != 1 || fetched.Load() != 1 {
		t.Fatalf("TLS stall did not switch to the manual route: HTTP %d, primary %d, reserve %d", w.Code, primaryConnections.Load(), fetched.Load())
	}
	select {
	case received := <-peerDone:
		if received == 0 {
			t.Fatal("VPN connected but never attempted TLS")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out VPN connection remained open")
	}
}

func TestInternalPosterFetchRejectsInvalidURLsAndRedirects(t *testing.T) {
	var calls int
	handler := newPosterFetchHandler(posterTestRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {"https://127.0.0.1/admin"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
	for _, tc := range []struct {
		url  string
		want int
	}{
		{"https://127.0.0.1/admin", http.StatusBadRequest},
		{"https://" + diagnosticHost + diagnosticImagePath, http.StatusBadGateway},
	} {
		r := httptest.NewRequest(http.MethodGet, httpx.PosterFetchPath+"?url="+url.QueryEscape(tc.url), nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatalf("poster allowlist expected %d, got %d", tc.want, w.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("poster request reached an unauthorized address: %d upstream calls", calls)
	}
}
