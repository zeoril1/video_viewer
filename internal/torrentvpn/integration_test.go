package torrentvpn

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// This test creates two real encrypted WireGuard peers over loopback UDP. The
// HTTP/DNS servers exist only inside the other peer's userspace network: ordinary
// host networking cannot reach them. It covers both HTTP proxy and HTTPS CONNECT.
func TestWireGuardProxyCarriesHTTPHTTPSAndDNSInsideTunnel(t *testing.T) {
	for _, mtu := range []int{1420, 1200} {
		t.Run(strconv.Itoa(mtu), func(t *testing.T) { testWireGuardProxyInsideTunnel(t, mtu) })
	}
}

func testWireGuardProxyInsideTunnel(t *testing.T, clientMTU int) {
	t.Helper()
	clientKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverIP := netip.MustParseAddr("10.44.0.2")
	tun, serverNet, err := netstack.CreateNetTUN([]netip.Addr{serverIP}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	serverDev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer serverDev.Close()
	ipc := fmt.Sprintf("private_key=%s\nlisten_port=0\npublic_key=%s\nallowed_ip=10.44.0.1/32\n", hex.EncodeToString(serverKey.Bytes()), hex.EncodeToString(clientKey.PublicKey().Bytes()))
	if err := serverDev.IpcSet(ipc); err != nil {
		t.Fatal("could not configure test WireGuard peer")
	}
	if err := serverDev.Up(); err != nil {
		t.Fatal("could not start test WireGuard peer")
	}
	state, err := serverDev.IpcGet()
	if err != nil {
		t.Fatal("could not inspect test WireGuard listener")
	}
	port := 0
	for _, line := range strings.Split(state, "\n") {
		if value, ok := strings.CutPrefix(line, "listen_port="); ok {
			port, _ = strconv.Atoi(value)
		}
	}
	if port == 0 {
		t.Fatal("test WireGuard peer did not bind a UDP port")
	}

	var dnsQueries atomic.Int32
	dnsConn, err := serverNet.ListenUDPAddrPort(netip.AddrPortFrom(serverIP, 53))
	if err != nil {
		t.Fatal(err)
	}
	defer dnsConn.Close()
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, address, err := dnsConn.ReadFrom(buffer)
			if err != nil {
				return
			}
			var query dnsmessage.Message
			if err := query.Unpack(buffer[:n]); err != nil {
				continue
			}
			dnsQueries.Add(1)
			response := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true, Authoritative: true, RecursionAvailable: true}, Questions: query.Questions}
			for _, q := range query.Questions {
				if q.Type == dnsmessage.TypeA {
					response.Answers = append(response.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AResource{A: serverIP.As4()}})
				}
			}
			packet, err := response.Pack()
			if err == nil {
				_, _ = dnsConn.WriteTo(packet, address)
			}
		}
	}()
	var received atomic.Int32
	var posterUnavailable atomic.Bool
	imageBody := diagnosticPNG(t)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == httpsControlHost && r.URL.Path == httpsControlPath {
			if r.TLS == nil || r.TLS.ServerName != httpsControlHost {
				t.Error("HTTPS control did not use its own verified TLS origin")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Host == diagnosticHost && r.URL.Path == diagnosticImagePath {
			if posterUnavailable.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(imageBody)
			return
		}
		received.Add(1)
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = io.WriteString(w, "encrypted-torrent-metadata")
	})
	listener, err := serverNet.ListenTCPAddrPort(netip.AddrPortFrom(serverIP, 80))
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second}
	go httpServer.Serve(listener)
	defer httpServer.Close()
	tlsListener, err := serverNet.ListenTCPAddrPort(netip.AddrPortFrom(serverIP, 443))
	if err != nil {
		t.Fatal(err)
	}
	tlsServer := httptest.NewUnstartedServer(handler)
	_ = tlsServer.Listener.Close()
	tlsServer.Listener = tlsListener
	certificate, roots := diagnosticTestCertificate(t, httpsControlHost)
	tlsServer.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	tlsServer.StartTLS()
	defer tlsServer.Close()

	config := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=10.44.0.1/32\nDNS=10.44.0.2\nMTU=%d\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:%d\nAllowedIPs=0.0.0.0/0\n", base64.StdEncoding.EncodeToString(clientKey.Bytes()), clientMTU, base64.StdEncoding.EncodeToString(serverKey.PublicKey().Bytes()), port)
	m := NewManager(filepath.Join(t.TempDir(), "wg0.conf"))
	defer m.Close()
	if _, err := m.Replace("loopback.conf", []byte(config)); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(NewProxyHandler(m))
	defer proxy.Close()
	proxyURL, _ := url.Parse(proxy.URL)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	for _, target := range []string{"http://torrent.test/file.torrent", "https://torrent.test/file.torrent"} {
		response, err := client.Get(target)
		if err != nil {
			t.Fatalf("encrypted proxy request failed: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || response.StatusCode != 200 || string(body) != "encrypted-torrent-metadata" {
			t.Fatalf("encrypted request returned status %d / err %v", response.StatusCode, err)
		}
	}
	if received.Load() != 2 || dnsQueries.Load() == 0 {
		t.Fatal("HTTP or destination DNS did not cross the encrypted tunnel")
	}
	// The diagnostic uses the same encrypted peer, fixed CDN hostname, real
	// in-tunnel DNS and a locally trusted certificate with the actual CDN SNI.
	// Ordinary host networking cannot reach this HTTP server's private netstack.
	options := defaultDiagnosticOptions()
	options.roots = roots
	result, err := m.check(context.Background(), options)
	if err != nil || !result.OK || !result.WireGuard.Available || result.WireGuard.MTU != clientMTU || result.WireGuard.LastHandshakeAt == nil || result.WireGuard.RXBytes == 0 || result.WireGuard.TXBytes == 0 {
		t.Fatalf("encrypted VPN diagnostic failed: %s %v", result.Message, err)
	}
	if result.UDP == nil || result.UDP.TunnelStartedAt.IsZero() || result.UDP.AddressFamily != "IPv4" || result.UDP.ActiveReaders == 0 ||
		result.UDP.WireGuard == nil || result.UDP.WireGuard.RXBytes == 0 || result.UDP.WireGuard.TXBytes == 0 {
		t.Fatalf("missing receive and send evidence for encrypted traffic: %#v", result.UDP)
	}
	if result.UDP.Namespace != nil && result.UDP.Namespace.Received == 0 {
		t.Fatal("Linux UDP counters did not record received WireGuard datagrams")
	}
	if result.HTTPSControl == nil || !result.HTTPSControl.OK || result.HTTPSControl.TLS == nil || result.HTTPSControl.TLS.ReceivedBytes == 0 {
		t.Fatalf("independent HTTPS control did not pass through the same WireGuard tunnel: %#v", result.HTTPSControl)
	}
	assertCheckSteps(t, result, "ok", "ok", "ok", "ok")
	posterUnavailable.Store(true)
	failedPoster, err := m.check(context.Background(), options)
	posterUnavailable.Store(false)
	if err != nil || failedPoster.OK || failedPoster.HTTPSControl == nil || !failedPoster.HTTPSControl.OK {
		t.Fatal("a successful HTTPS control replaced the failed poster result")
	}
	assertCheckSteps(t, failedPoster, "ok", "ok", "ok", "error")
	// The comparison preserves the same verified TLS and image request inside
	// the encrypted peer; only the first ClientHello record framing changes.
	fragmentCtx, cancelFragment := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFragment()
	fragmentTCP, err := m.DialContext(fragmentCtx, "tcp", net.JoinHostPort(serverIP.String(), "443"))
	if err != nil {
		t.Fatal(err)
	}
	defer fragmentTCP.Close()
	fragmentTLS, fragmentTraffic, applied, err := diagnosticHandshake(fragmentCtx, fragmentTCP, roots, true)
	if err != nil || !applied || fragmentTraffic.ReceivedBytes == 0 {
		t.Fatalf("fragmented verified TLS did not cross WireGuard: applied=%v err=%v", applied, err)
	}
	fragmentRequest, _ := http.NewRequestWithContext(fragmentCtx, http.MethodGet, "https://"+diagnosticHost+diagnosticImagePath, nil)
	if err := fragmentRequest.Write(fragmentTLS); err != nil {
		t.Fatal(err)
	}
	fragmentResponse, err := http.ReadResponse(bufio.NewReader(fragmentTLS), fragmentRequest)
	if err != nil {
		t.Fatal(err)
	}
	fragmentBody, err := io.ReadAll(fragmentResponse.Body)
	_ = fragmentResponse.Body.Close()
	if err != nil || fragmentResponse.StatusCode != http.StatusOK || string(fragmentBody) != string(imageBody) {
		t.Fatal("fragmented TLS did not return the test image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	oldConnection, err := m.DialContext(ctx, "tcp", "torrent.test:80")
	cancel()
	if err != nil {
		t.Fatal("could not create connection before replacement")
	}
	defer oldConnection.Close()
	if _, err := m.Replace("replacement.conf", []byte(config)); err != nil {
		t.Fatal(err)
	}
	if _, err := oldConnection.Write([]byte("GET / HTTP/1.0\r\n\r\n")); err == nil {
		t.Fatal("replacement left a connection on the old VPN alive")
	}
	// Close invalidates existing TCP/CONNECT sessions, and a dead tunnel must not
	// accidentally use the ordinary host network for a still-reachable target.
	m.Close()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := m.DialContext(ctx, "tcp", net.JoinHostPort(serverIP.String(), "80")); err == nil {
		t.Fatal("closed manager continued to open VPN connections")
	}
}
