package proxycheck

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zeoril1/video_viewer/internal/vless"
)

type vlessNetwork interface {
	DialContext(context.Context, string, string, string) (net.Conn, error)
	Close()
}

func isVLESS(raw string) bool { return strings.HasPrefix(strings.ToLower(raw), "vless://") }

// Only public node metadata reaches the table. The UUID and transport keys
// remain in the internal candidate/configuration, never in available items.
func publicItem(item Item) Item {
	if isVLESS(item.Address) {
		profile, err := vless.Parse(item.Address)
		if err == nil {
			item.Address, item.Name, item.Protocol = profile.Address, profile.Name, "vless"
		} else {
			item.Address, item.Name, item.Protocol = "vless://invalid", "", "vless"
		}
	} else if parsed, err := url.Parse(item.Address); err == nil {
		item.Protocol = parsed.Scheme
	}
	return item
}

func (m *Manager) vlessTransport(raw string) *http.Transport {
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return m.vless.DialContext(ctx, raw, network, address)
		},
		TLSClientConfig: m.tlsConfig, TLSHandshakeTimeout: 5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second, MaxResponseHeaderBytes: 32 << 10,
		MaxIdleConns: 8, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		ForceAttemptHTTP2: false,
	}
}
