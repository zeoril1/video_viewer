// Package vless provides outbound-only, embedded Xray connections. It creates
// neither listening sockets nor host routes and never falls back to direct.
package vless

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

type Profile struct {
	earlyData                                                                     uint32
	URI                                                                           string // Full canonical credentials: internal storage only, never logs/UI.
	Address                                                                       string // Redacted public endpoint, without UUID or query parameters.
	Name                                                                          string
	host                                                                          string
	port                                                                          uint16
	id, transport, security, flow, serverName, fingerprint, wsHost, path, spiderX string
	alpn                                                                          []string
	publicKey, shortID                                                            []byte
	rootCA                                                                        []byte // Local protocol tests only; never populated from a URI.
}

var errProfile = errors.New("Некорректная или неподдерживаемая ссылка VLESS")

func Parse(raw string) (Profile, error) {
	var p Profile
	if len(raw) > 8192 || strings.ContainsAny(raw, "\r\n\x00") {
		return p, errProfile
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "vless" || u.User == nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return p, errProfile
	}
	if _, hasPassword := u.User.Password(); hasPassword {
		return p, errProfile
	}
	id, err := uuid.Parse(u.User.Username())
	if err != nil || id == uuid.Nil {
		return p, errProfile
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || !publicHost(u.Hostname()) {
		return p, errProfile
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return p, errProfile
	}
	allowed := map[string]bool{"type": true, "security": true, "flow": true, "encryption": true, "sni": true, "fp": true, "pbk": true, "sid": true, "spx": true, "host": true, "path": true, "alpn": true, "allowInsecure": true, "insecure": true, "headerType": true}
	for key, values := range q {
		if !allowed[key] || len(values) != 1 || strings.ContainsAny(values[0], "\r\n\x00") {
			return p, errProfile
		}
	}
	for _, key := range []string{"allowInsecure", "insecure"} {
		if v := strings.ToLower(q.Get(key)); v != "" && v != "0" && v != "false" {
			return p, errors.New("VLESS требует проверку TLS-сертификатов")
		}
		q.Del(key)
	}
	if v := q.Get("encryption"); v != "" && v != "none" {
		return p, errProfile
	}
	if v := q.Get("headerType"); v != "" && v != "none" {
		return p, errProfile
	}
	q.Del("headerType")
	p.host = strings.ToLower(u.Hostname())
	p.port = uint16(port)
	p.id = id.String()
	p.transport = strings.ToLower(q.Get("type"))
	switch p.transport {
	case "", "tcp", "raw":
		p.transport = "raw"
	case "ws", "websocket":
		p.transport = "ws"
	default:
		return Profile{}, errProfile
	}
	p.security = strings.ToLower(q.Get("security"))
	if p.security != "tls" && p.security != "reality" {
		return Profile{}, errors.New("Поддерживаются VLESS с TLS или REALITY")
	}
	p.flow = q.Get("flow")
	if p.flow != "" && p.flow != "xtls-rprx-vision" && p.flow != "xtls-rprx-vision-udp443" {
		return Profile{}, errProfile
	}
	if p.flow != "" && p.transport != "raw" {
		return Profile{}, errProfile
	}
	p.fingerprint = strings.ToLower(q.Get("fp"))
	if p.fingerprint == "" && p.security == "reality" {
		p.fingerprint = "chrome"
	}
	if p.fingerprint != "" && (p.fingerprint == "unsafe" || p.fingerprint == "hellogolang" || xtls.GetFingerprint(p.fingerprint) == nil) {
		return Profile{}, errProfile
	}
	p.serverName = q.Get("sni")
	if p.serverName == "" {
		p.serverName = p.host
	}
	if !publicHost(p.serverName) {
		return Profile{}, errProfile
	}
	p.path = q.Get("path")
	if p.path == "" {
		p.path = "/"
	}
	if len(p.path) > 2048 || !strings.HasPrefix(p.path, "/") {
		return Profile{}, errProfile
	}
	if p.transport == "ws" {
		pathURL, err := url.Parse(p.path)
		if err != nil || pathURL.Host != "" {
			return Profile{}, errProfile
		}
		pathQuery := pathURL.Query()
		if text := pathQuery.Get("ed"); text != "" {
			n, err := strconv.ParseUint(text, 10, 16)
			if err != nil {
				return Profile{}, errProfile
			}
			p.earlyData = uint32(n)
			pathQuery.Del("ed")
			pathURL.RawQuery = pathQuery.Encode()
			p.path = pathURL.String()
		}
	}
	p.wsHost = q.Get("host")
	if p.wsHost == "" {
		p.wsHost = p.serverName
	}
	if !validAuthority(p.wsHost) {
		return Profile{}, errProfile
	}
	if p.security == "reality" {
		if p.transport != "raw" || q.Get("sni") == "" {
			return Profile{}, errProfile
		}
		p.publicKey, err = base64.RawURLEncoding.DecodeString(q.Get("pbk"))
		if err != nil || len(p.publicKey) != 32 {
			return Profile{}, errProfile
		}
		sid := q.Get("sid")
		if len(sid) > 16 || len(sid)%2 != 0 {
			return Profile{}, errProfile
		}
		decoded, err := hex.DecodeString(sid)
		if err != nil {
			return Profile{}, errProfile
		}
		p.shortID = make([]byte, 8)
		copy(p.shortID, decoded)
		p.spiderX = q.Get("spx")
		if p.spiderX == "" {
			p.spiderX = "/"
		}
		if len(p.spiderX) > 2048 || !strings.HasPrefix(p.spiderX, "/") {
			return Profile{}, errProfile
		}
	}
	if s := q.Get("alpn"); s != "" {
		for _, v := range strings.Split(s, ",") {
			v = strings.TrimSpace(v)
			if v == "" || len(v) > 255 {
				return Profile{}, errProfile
			}
			p.alpn = append(p.alpn, v)
		}
	}
	u.User = url.User(p.id)
	u.Host = net.JoinHostPort(p.host, strconv.Itoa(port))
	u.Path = ""
	q.Set("type", p.transport)
	q.Set("security", p.security)
	q.Set("encryption", "none")
	if p.fingerprint != "" {
		q.Set("fp", p.fingerprint)
	}
	u.RawQuery = q.Encode()
	p.Name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, u.Fragment)
	if len([]rune(p.Name)) > 120 {
		p.Name = string([]rune(p.Name)[:120])
	}
	if strings.Contains(p.Name, p.id) || strings.Contains(p.Name, "vless://") {
		p.Name = ""
	}
	u.Fragment = p.Name
	p.URI = u.String()
	p.Address = "vless://" + u.Host
	if p.Name == "" {
		p.Name = p.Address
	}
	return p, nil
}

func validAuthority(raw string) bool {
	if publicHost(raw) {
		return true
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || !publicHost(host) {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n <= 65535
}

func publicHost(host string) bool {
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicIP(ip)
	}
	host = strings.ToLower(host)
	if len(host) > 253 || !strings.Contains(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".home", ".internal", ".test", ".invalid", ".onion"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	for _, part := range strings.Split(host, ".") {
		if part == "" || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

var excludedIPs = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("fec0::/10"),
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range excludedIPs {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
