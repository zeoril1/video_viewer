// Package proxycheck routes traffic through manually configured proxies.
// It performs no discovery, probes, or background network requests.
package proxycheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/zeoril1/video_viewer/internal/vless"
)

const maxCandidates = 300
const maxConfigBytes = 256 << 10

type Config struct {
	Enabled bool     `json:"enabled"`
	Static  []string `json:"static"`
}

func DefaultConfig() Config      { return Config{Enabled: true, Static: []string{}} }
func copyConfig(c Config) Config { c.Static = append([]string{}, c.Static...); return c }

func validateConfig(c Config) (Config, error) {
	if len(c.Static) > maxCandidates {
		return Config{}, errors.New("Допускается не более 300 заданных прокси")
	}
	out := Config{Enabled: c.Enabled, Static: []string{}}
	seen := make(map[string]bool)
	for _, raw := range c.Static {
		address, ok := normalizeProxy(raw)
		if !ok {
			return Config{}, errors.New("Укажите корректный публичный HTTP(S), SOCKS4/4a/5/5h-прокси или VLESS-ссылку")
		}
		if !seen[address] {
			seen[address] = true
			out.Static = append(out.Static, address)
		}
	}
	encoded, err := json.MarshalIndent(out, "", "  ")
	if err != nil || len(encoded)+1 > maxConfigBytes {
		return Config{}, errors.New("Список прокси превышает допустимый размер настроек")
	}
	return out, nil
}

func normalizeProxy(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if isVLESS(raw) {
		profile, err := vless.Parse(raw)
		return profile.URI, err == nil
	}
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\t ") {
		return "", false
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https", "socks4", "socks4a", "socks5", "socks5h":
	default:
		return "", false
	}
	if u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || !publicHost(u.Hostname()) {
		return "", false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	if u.User != nil {
		username := u.User.Username()
		password, hasPassword := u.User.Password()
		if !safeCredential(username) || !safeCredential(password) || len(username) > 255 || len(password) > 255 {
			return "", false
		}
		switch u.Scheme {
		case "socks4", "socks4a":
			if hasPassword {
				return "", false
			}
		case "socks5", "socks5h":
			if username == "" || !hasPassword || password == "" {
				return "", false
			}
		case "http", "https":
			if strings.Contains(username, ":") {
				return "", false
			}
		}
	}
	return (&url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(strings.ToLower(u.Hostname()), strconv.Itoa(port)), User: u.User}).String(), true
}
func safeCredential(value string) bool {
	for _, r := range value {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

// Proxy endpoint names are resolved and pinned to public IPs only when used.
// Destination names are sent to the proxy, not to the host resolver.
func publicHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicIP(ip)
	}
	host = strings.ToLower(host)
	if len(host) > 253 || !strings.Contains(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home", ".test", ".invalid", ".onion"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

var nonPublicNets = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fec0::/10"),
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range nonPublicNets {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
func readConfig(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil || len(data) > maxConfigBytes {
		return Config{}, errors.New("Не удалось прочитать сохранённые настройки прокси")
	}
	// Legacy sources/latency settings are ignored; only manual entries survive.
	var c Config
	decoder := json.NewDecoder(bytes.NewReader(data))
	if decoder.Decode(&c) != nil || decoder.Decode(new(any)) != io.EOF {
		return Config{}, errors.New("Некорректные сохранённые настройки прокси")
	}
	return validateConfig(c)
}
func saveConfig(path string, c Config) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".proxy-config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(append(data, '\n'))
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
