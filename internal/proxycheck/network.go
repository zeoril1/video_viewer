package proxycheck

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type dialFunc func(context.Context, string, string) (net.Conn, error)
type lookupFunc func(context.Context, string, string) ([]netip.Addr, error)

var errEndpointDNS = errors.New("public endpoint DNS failed")
var errNonPublicEndpoint = errors.New("public endpoint DNS returned a private or reserved address")
var errProxyProtocol = errors.New("Некорректный ответ прокси")

func dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !publicHost(host) {
		return nil, errNonPublicEndpoint
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, errEndpointDNS
	}
	return dialResolvedPublic(ctx, network, port, ips, (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext)
}
func dialResolvedPublic(ctx context.Context, network, port string, ips []netip.Addr, dial dialFunc) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, errEndpointDNS
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return nil, errNonPublicEndpoint
		}
	}
	var last error
	for _, ip := range ips {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		connection, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return connection, nil
		}
		last = err
	}
	return nil, last
}
func (m *Manager) endpointDial(ctx context.Context, network, address string, generation uint64) (net.Conn, error) {
	connection, err := m.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return m.track(connection, generation)
}

// net/http can detach a connection dial from the individual request. Keep
// that work bounded, generation-scoped, and included in Manager.Close's wait.
func (m *Manager) transportDial(ctx context.Context, configCtx context.Context, generation uint64, dial func(context.Context) (net.Conn, error)) (net.Conn, error) {
	m.mu.Lock()
	if m.closed || m.generation != generation {
		m.mu.Unlock()
		return nil, net.ErrClosed
	}
	m.wg.Add(1)
	m.mu.Unlock()
	defer m.wg.Done()
	ctx, cancel := context.WithTimeout(ctx, routeAttemptTimeout)
	stop := context.AfterFunc(configCtx, cancel)
	defer func() { stop(); cancel() }()
	if configCtx.Err() != nil {
		return nil, net.ErrClosed
	}
	return dial(ctx)
}

func (m *Manager) proxyTransport(raw string, generation uint64, configCtx context.Context) *http.Transport {
	u, _ := url.Parse(raw)
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if m.tlsConfig != nil {
		cfg = m.tlsConfig.Clone()
	}
	cfg.InsecureSkipVerify = false
	transport := &http.Transport{
		TLSClientConfig: cfg, TLSHandshakeTimeout: 3 * time.Second, ResponseHeaderTimeout: 3 * time.Second,
		MaxResponseHeaderBytes: 32 << 10, MaxIdleConns: 8, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second, ForceAttemptHTTP2: false,
	}
	if u.Scheme == "http" || u.Scheme == "https" {
		transport.Proxy = http.ProxyURL(u)
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != u.Host {
				return nil, ErrUnavailable
			}
			return m.transportDial(ctx, configCtx, generation, func(ctx context.Context) (net.Conn, error) {
				return m.endpointDial(ctx, network, address, generation)
			})
		}
	} else {
		transport.Proxy = nil
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			return m.transportDial(ctx, configCtx, generation, func(ctx context.Context) (net.Conn, error) {
				return m.openManualTunnel(ctx, raw, network, address, generation)
			})
		}
	}
	return transport
}
func validDestination(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || !publicHost(host) {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}
func requestDestination(r *http.Request) bool {
	if r == nil || r.URL == nil || (r.URL.Scheme != "http" && r.URL.Scheme != "https") || r.URL.User != nil || r.URL.Opaque != "" {
		return false
	}
	port := r.URL.Port()
	if port == "" {
		port = "80"
		if r.URL.Scheme == "https" {
			port = "443"
		}
	}
	return validDestination(net.JoinHostPort(r.URL.Hostname(), port)) && !strings.ContainsAny(r.Host, "\r\n")
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (m *Manager) openManualTunnel(ctx context.Context, raw, network, destination string, generation uint64) (net.Conn, error) {
	if !validDestination(destination) {
		return nil, errProxyProtocol
	}
	if isVLESS(raw) {
		connection, err := m.vless.DialContext(ctx, raw, network, destination)
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			_ = connection.Close()
			return nil, ctx.Err()
		}
		return m.track(connection, generation)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errProxyProtocol
	}
	// Classic SOCKS4 has no hostname field. Resolve only for this explicit
	// scheme; SOCKS4a and both SOCKS5 spellings keep destination DNS remote.
	if u.Scheme == "socks4" {
		host, port, _ := net.SplitHostPort(destination)
		ip, parseErr := netip.ParseAddr(host)
		if parseErr != nil {
			ips, lookupErr := m.lookup(ctx, "ip4", host)
			if lookupErr != nil || len(ips) == 0 {
				return nil, errEndpointDNS
			}
			for _, candidate := range ips {
				if !candidate.Is4() || !publicIP(candidate) {
					return nil, errNonPublicEndpoint
				}
			}
			ip = ips[0]
		}
		if !ip.Is4() {
			return nil, errProxyProtocol
		}
		destination = net.JoinHostPort(ip.String(), port)
	}
	connection, err := m.endpointDial(ctx, "tcp", u.Host, generation)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = connection.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	deadline := time.Now().Add(routeAttemptTimeout)
	if d, has := ctx.Deadline(); has && d.Before(deadline) {
		deadline = d
	}
	_ = connection.SetDeadline(deadline)
	var tunnel net.Conn = connection
	switch u.Scheme {
	case "http", "https":
		if u.Scheme == "https" {
			cfg := &tls.Config{MinVersion: tls.VersionTLS12}
			if m.tlsConfig != nil {
				cfg = m.tlsConfig.Clone()
			}
			cfg.ServerName = u.Hostname()
			cfg.InsecureSkipVerify = false
			secured := tls.Client(connection, cfg)
			if err := secured.HandshakeContext(ctx); err != nil {
				return nil, err
			}
			tunnel = secured
		}
		auth := ""
		if u.User != nil {
			password, _ := u.User.Password()
			auth = "Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+password)) + "\r\n"
		}
		if _, err := fmt.Fprintf(tunnel, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: video-viewer-proxy/1\r\n%s\r\n", destination, destination, auth); err != nil {
			return nil, err
		}
		reader := bufio.NewReader(tunnel)
		header := make([]byte, 0, 1024)
		for len(header) < 16<<10 {
			b, readErr := reader.ReadByte()
			if readErr != nil {
				return nil, readErr
			}
			header = append(header, b)
			if bytes.HasSuffix(header, []byte("\r\n\r\n")) {
				break
			}
		}
		if !bytes.HasSuffix(header, []byte("\r\n\r\n")) {
			return nil, errProxyProtocol
		}
		response, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(header)), &http.Request{Method: http.MethodConnect})
		if err != nil {
			return nil, errProxyProtocol
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, errProxyProtocol
		}
		tunnel = &bufferedConn{Conn: tunnel, reader: reader}
	case "socks4", "socks4a", "socks5", "socks5h":
		if err := openSOCKSTunnel(ctx, tunnel, u, destination); err != nil {
			return nil, err
		}
	default:
		return nil, errProxyProtocol
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !stop() && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	_ = tunnel.SetDeadline(time.Time{})
	ok = true
	return tunnel, nil
}
