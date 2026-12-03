package proxycheck

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

type socksStep struct{ request, response []byte }

func socksIPv4Request(user string, ip [4]byte) []byte {
	request := []byte{4, 1, 1, 187}
	request = append(request, ip[:]...)
	request = append(request, user...)
	return append(request, 0)
}
func socks4aRequest(user, host string) []byte {
	request := socksIPv4Request(user, [4]byte{0, 0, 0, 1})
	request = append(request, host...)
	return append(request, 0)
}
func socks5Request(host string) []byte {
	request := []byte{5, 1, 0}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4() {
			address := ip.As4()
			request = append(request, 1)
			request = append(request, address[:]...)
		} else {
			address := ip.As16()
			request = append(request, 4)
			request = append(request, address[:]...)
		}
	} else {
		request = append(request, 3, byte(len(host)))
		request = append(request, host...)
	}
	return binary.BigEndian.AppendUint16(request, 443)
}
func socksNoAuthSteps(host string) []socksStep {
	return []socksStep{{[]byte{5, 1, 0}, []byte{5, 0}}, {socks5Request(host), []byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}}}
}
func runSOCKSScript(connection net.Conn, steps []socksStep) error {
	for _, step := range steps {
		data := make([]byte, len(step.request))
		if _, err := io.ReadFull(connection, data); err != nil {
			return err
		}
		if !bytes.Equal(data, step.request) {
			return errors.New("unexpected SOCKS wire request")
		}
		if err := socksWrite(connection, step.response); err != nil {
			return err
		}
	}
	return nil
}
func TestManualSOCKSProtocolsAuthRemoteDNSAndReturnedConnectionLifetime(t *testing.T) {
	v6 := "2001:4860:4860::8888"
	authRequest := append([]byte{1, 5}, []byte("alice")...)
	authRequest = append(authRequest, 6)
	authRequest = append(authRequest, []byte("secret")...)
	for _, test := range []struct {
		name, proxy, target string
		lookups             int
		steps               []socksStep
	}{
		{"SOCKS4 IPv4 user", "socks4://userid@8.8.8.8:1080", "8.8.4.4:443", 0, []socksStep{{socksIPv4Request("userid", [4]byte{8, 8, 4, 4}), []byte{0, 90, 0, 0, 0, 0, 0, 0}}}},
		{"SOCKS4 local IPv4 DNS", "socks4://8.8.8.8:1080", "example.com:443", 1, []socksStep{{socksIPv4Request("", [4]byte{8, 8, 4, 4}), []byte{0, 90, 0, 0, 0, 0, 0, 0}}}},
		{"SOCKS4a remote DNS", "socks4a://userid@8.8.8.8:1080", "example.com:443", 0, []socksStep{{socks4aRequest("userid", "example.com"), []byte{0, 90, 0, 0, 0, 0, 0, 0}}}},
		{"SOCKS5 remote DNS", "socks5://8.8.8.8:1080", "example.com:443", 0, socksNoAuthSteps("example.com")},
		{"SOCKS5h remote DNS", "socks5h://8.8.8.8:1080", "example.com:443", 0, socksNoAuthSteps("example.com")},
		{"SOCKS5 IPv4", "socks5://8.8.8.8:1080", "8.8.4.4:443", 0, socksNoAuthSteps("8.8.4.4")},
		{"SOCKS5 IPv6 and auth", "socks5h://alice:secret@8.8.8.8:1080", "[" + v6 + "]:443", 0, []socksStep{{[]byte{5, 1, 2}, []byte{5, 2}}, {authRequest, []byte{1, 0}}, {socks5Request(v6), []byte{5, 0, 0, 3, 3, 'b', 'n', 'd', 0, 0}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, test.proxy)
			lookups := 0
			m.lookup = func(_ context.Context, network, host string) ([]netip.Addr, error) {
				lookups++
				if network != "ip4" || host != "example.com" {
					t.Error("invalid classic SOCKS4 DNS lookup")
				}
				return []netip.Addr{netip.MustParseAddr("8.8.4.4")}, nil
			}
			done := make(chan error, 1)
			m.dial = func(_ context.Context, network, address string) (net.Conn, error) {
				if network != "tcp" || address != "8.8.8.8:1080" {
					t.Error("direct destination dial")
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if err := runSOCKSScript(server, test.steps); err != nil {
						done <- err
						return
					}
					_, err := io.WriteString(server, "trailing")
					done <- err
				}()
				return client, nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			connection, err := m.DialContext(ctx, "tcp", test.target)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(connection)
			connection.Close()
			if err != nil || string(data) != "trailing" || lookups != test.lookups {
				t.Fatalf("handshake/lifetime/DNS failed: %q err=%v lookups=%d", data, err, lookups)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("SOCKS mock leaked")
			}
		})
	}
}
func TestManualSOCKSRejectsAuthenticationMalformedAndTruncatedReplies(t *testing.T) {
	for _, test := range []struct {
		name, proxy string
		steps       []socksStep
	}{
		{"SOCKS4 reject", "socks4://8.8.8.8:1080", []socksStep{{socksIPv4Request("", [4]byte{8, 8, 4, 4}), []byte{0, 91, 0, 0, 0, 0, 0, 0}}}},
		{"SOCKS4 wrong version", "socks4://8.8.8.8:1080", []socksStep{{socksIPv4Request("", [4]byte{8, 8, 4, 4}), []byte{4, 90, 0, 0, 0, 0, 0, 0}}}},
		{"SOCKS4 truncated", "socks4://8.8.8.8:1080", []socksStep{{socksIPv4Request("", [4]byte{8, 8, 4, 4}), []byte{0, 90}}}},
		{"SOCKS5 auth rejected", "socks5://user:pass@8.8.8.8:1080", []socksStep{{[]byte{5, 1, 2}, []byte{5, 255}}}},
		{"SOCKS5 password rejected", "socks5://user:pass@8.8.8.8:1080", []socksStep{{[]byte{5, 1, 2}, []byte{5, 2}}, {[]byte{1, 4, 'u', 's', 'e', 'r', 4, 'p', 'a', 's', 's'}, []byte{1, 1}}}},
		{"SOCKS5 wrong reserved byte", "socks5://8.8.8.8:1080", []socksStep{{[]byte{5, 1, 0}, []byte{5, 0}}, {socks5Request("8.8.4.4"), []byte{5, 0, 1, 1}}}},
		{"SOCKS5 invalid address type", "socks5://8.8.8.8:1080", []socksStep{{[]byte{5, 1, 0}, []byte{5, 0}}, {socks5Request("8.8.4.4"), []byte{5, 0, 0, 9}}}},
		{"SOCKS5 truncated address", "socks5://8.8.8.8:1080", []socksStep{{[]byte{5, 1, 0}, []byte{5, 0}}, {socks5Request("8.8.4.4"), []byte{5, 0, 0, 1, 0}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, test.proxy)
			done := make(chan error, 1)
			m.dial = func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() { defer server.Close(); done <- runSOCKSScript(server, test.steps) }()
				return client, nil
			}
			connection, err := m.DialContext(context.Background(), "tcp", "8.8.4.4:443")
			if err == nil {
				connection.Close()
				t.Fatal("invalid SOCKS reply accepted")
			}
			if err != ErrUnavailable {
				t.Fatal("raw protocol failure exposed")
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("SOCKS mock leaked")
			}
		})
	}
}
func TestClassicSOCKS4RejectsPrivateDNSAndIPv6WithoutOriginDial(t *testing.T) {
	m := newNetworkTestManager(t)
	setNetworkTestConfig(t, m, "socks4://8.8.8.8:1080")
	dials := 0
	m.dial = func(context.Context, string, string) (net.Conn, error) { dials++; return nil, errors.New("unexpected") }
	m.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.4.4"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	if _, err := m.DialContext(context.Background(), "tcp", "example.com:443"); err == nil {
		t.Fatal("private classic SOCKS4 DNS answer accepted")
	}
	if _, err := m.DialContext(context.Background(), "tcp", "[2001:4860:4860::8888]:443"); err == nil {
		t.Fatal("unsupported SOCKS4 IPv6 accepted")
	}
	if dials != 0 {
		t.Fatal("invalid classic SOCKS4 destination reached a socket")
	}
}
func TestManualSOCKSActuallyTransportsVerifiedHTTPS(t *testing.T) {
	for _, scheme := range []string{"socks4", "socks4a", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS == nil || r.TLS.ServerName != "example.com" {
					t.Error("origin SNI missing")
				}
				_, _ = io.WriteString(w, "verified image")
			}))
			defer origin.Close()
			m := newNetworkTestManager(t)
			setNetworkTestConfig(t, m, scheme+"://8.8.8.8:1080")
			m.tlsConfig = trustNetworkCertificates(origin.Certificate())
			m.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("8.8.4.4")}, nil
			}
			steps := socksNoAuthSteps("example.com")
			if scheme == "socks4" {
				steps = []socksStep{{socksIPv4Request("", [4]byte{8, 8, 4, 4}), []byte{0, 90, 0, 0, 0, 0, 0, 0}}}
			}
			if scheme == "socks4a" {
				steps = []socksStep{{socks4aRequest("", "example.com"), []byte{0, 90, 0, 0, 0, 0, 0, 0}}}
			}
			done := make(chan error, 1)
			m.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != "8.8.8.8:1080" {
					t.Error("direct origin dial")
				}
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					if err := runSOCKSScript(server, steps); err != nil {
						done <- err
						return
					}
					upstream, err := net.DialTimeout("tcp", origin.Listener.Addr().String(), time.Second)
					if err != nil {
						done <- err
						return
					}
					defer upstream.Close()
					copied := make(chan struct{})
					go func() { _, _ = io.Copy(server, upstream); server.Close(); close(copied) }()
					_, _ = io.Copy(upstream, server)
					upstream.Close()
					server.Close()
					<-copied
					done <- nil
				}()
				return client, nil
			}
			request, _ := http.NewRequest(http.MethodGet, "https://example.com/image", nil)
			response, err := m.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(body) != "verified image" || response.TLS == nil || len(response.TLS.VerifiedChains) == 0 {
				t.Fatal("SOCKS did not carry verified HTTPS")
			}
			m.Close()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("SOCKS relay leaked")
			}
		})
	}
}

type shortSOCKSWriter struct{ bytes.Buffer }

func (w *shortSOCKSWriter) Write(data []byte) (int, error) {
	return w.Buffer.Write(data[:min(2, len(data))])
}
func TestSOCKSWriteHandlesPartialWrites(t *testing.T) {
	var writer shortSOCKSWriter
	if err := socksWrite(&writer, []byte("handshake")); err != nil || writer.String() != "handshake" {
		t.Fatal("partial SOCKS writes lost bytes")
	}
}
