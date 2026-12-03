package proxycheck

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestManualProxyConfigNormalizesAddressesAndKeepsOrder(t *testing.T) {
	const profile = "vless://11111111-1111-4111-8111-111111111111@8.8.8.8:443?encryption=none&security=tls&type=raw"
	c, err := validateConfig(Config{Enabled: true, Static: []string{
		"  8.8.8.8:8080 ", "http://8.8.8.8:8080/", "https://user:p%40ss@PROXY.example:8443",
		"socks4://userid@1.1.1.1:1080", "socks4a://proxy.example:1080",
		"socks5://user:pass@9.9.9.9:1080", "socks5h://[2606:4700:4700::1111]:1080",
		profile,
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Enabled: true, Static: []string{
		"http://8.8.8.8:8080", "https://user:p%40ss@proxy.example:8443",
		"socks4://userid@1.1.1.1:1080", "socks4a://proxy.example:1080",
		"socks5://user:pass@9.9.9.9:1080", "socks5h://[2606:4700:4700::1111]:1080",
		profile,
	}}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("unexpected normalized proxy configuration: %#v", c)
	}
}

func TestManualProxyConfigRejectsUnsafeAndInvalidAddresses(t *testing.T) {
	const secret = "test-credential"
	for _, tc := range []struct{ name, uri string }{
		{"loopback", "http://user:" + secret + "@127.0.0.1:80"},
		{"private", "socks5://user:" + secret + "@192.168.1.1:1080"},
		{"internal", "https://user:" + secret + "@metadata.google.internal:443"},
		{"bad port", "socks4://" + secret + "@proxy.example:65536"},
		{"path", "http://user:" + secret + "@proxy.example:80/file"},
		{"auth line break", "http://user:" + secret + "%0A@proxy.example:80"},
		{"SOCKS4 password", "socks4a://user:" + secret + "@proxy.example:1080"},
		{"missing SOCKS5 password", "socks5h://" + secret + "@proxy.example:1080"},
		{"unsupported scheme", "ftp://user:" + secret + "@proxy.example:21"},
		{"invalid VLESS", "vless://" + secret + "@proxy.example:443?security=tls"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateConfig(Config{Enabled: true, Static: []string{tc.uri}})
			if err == nil {
				t.Fatal("invalid proxy accepted")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatal("proxy validation error exposes credentials")
			}
		})
	}
	for _, host := range []string{"::1", "::ffff:127.0.0.1", "192.168.1.1", "172.18.0.3", "169.254.169.254", "100.64.1.2", "fc00::1", "fec0::1", "192.0.2.2", "203.0.113.1"} {
		if publicIP(netip.MustParseAddr(host)) {
			t.Errorf("nonpublic IP accepted %s", host)
		}
	}
}

func TestDNSPinningRejectsMixedAnswersBeforeDial(t *testing.T) {
	dials := 0
	dial := func(context.Context, string, string) (net.Conn, error) {
		dials++
		return nil, errors.New("injected dial")
	}
	_, err := dialResolvedPublic(context.Background(), "tcp", "443", []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("127.0.0.1")}, dial)
	if err == nil || dials != 0 {
		t.Fatalf("mixed DNS answers reached dial: calls=%d err=%v", dials, err)
	}
	_, _ = dialResolvedPublic(context.Background(), "tcp", "443", []netip.Addr{netip.MustParseAddr("8.8.8.8")}, func(_ context.Context, _, address string) (net.Conn, error) {
		if address != "8.8.8.8:443" {
			t.Errorf("DNS was resolved a second time: %s", address)
		}
		dials++
		return nil, errors.New("injected dial")
	})
	if dials != 1 {
		t.Fatal("public checked IP was not dialed")
	}
}

func TestPersistentConfigAtomicReloadAndBadStoredRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxies.json")
	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if status := m.Status(); !status.Config.Enabled || status.Configured != 0 || len(status.Config.Static) != 0 {
		t.Fatalf("unexpected default proxy settings: %#v", status)
	}
	const address = "socks5://user:pass@8.8.8.8:1080"
	if _, err := m.Replace(Config{Enabled: false, Static: []string{address}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("configuration mode %o", info.Mode().Perm())
	}
	config, err := readConfig(path)
	if err != nil || config.Enabled || !reflect.DeepEqual(config.Static, []string{address}) {
		t.Fatalf("reloaded settings: %#v err=%v", config, err)
	}
	before := readProxyConfigFile(t, path)
	if _, err = m.Replace(Config{Enabled: true, Static: []string{"socks5h://user:pass@127.0.0.1:1080"}}); err == nil {
		t.Fatal("invalid replacement was accepted")
	}
	if !bytes.Equal(before, readProxyConfigFile(t, path)) {
		t.Fatal("invalid replacement changed persistent config")
	}
	m.Close()
	broken := []byte("{\"enabled\":true,\"static\":[this is broken")
	if err := os.WriteFile(path, broken, 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewManager(path)
	if err == nil || recovered == nil {
		t.Fatal("bad config did not return repairable manager and error")
	}
	defer recovered.Close()
	if status := recovered.Status(); status.Config.Enabled || status.Configured != 0 {
		t.Fatalf("unsafe bad-config state %#v", status)
	}
	if !bytes.Equal(broken, readProxyConfigFile(t, path)) {
		t.Fatal("corrupt original was overwritten")
	}
	if _, err := recovered.Replace(Config{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".proxy-config-*")); len(files) != 0 {
		t.Fatalf("temporary config leaked %v", files)
	}
}

func TestLegacyConfigPreservesManualEntriesAndIgnoresDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxies.json")
	legacy := "{\"enabled\":false,\"sources\":[\"https://subscription.example/list\"],\"static\":[\"8.8.8.8:8080\"],\"max_latency_ms\":1000}"
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	status := m.Status()
	want := Config{Enabled: false, Static: []string{"http://8.8.8.8:8080"}}
	if status.Configured != 1 || !reflect.DeepEqual(status.Config, want) {
		t.Fatalf("manual entries did not survive migration: %#v", status)
	}
	if _, err := m.Replace(status.Config); err != nil {
		t.Fatal(err)
	}
	saved := readProxyConfigFile(t, path)
	for _, old := range []string{"sources", "max_latency_ms", "subscription.example"} {
		if bytes.Contains(saved, []byte(old)) {
			t.Fatalf("stored config still contains legacy setting %q", old)
		}
	}
}

func TestManualConfigLimitsCandidateCount(t *testing.T) {
	c := Config{Static: make([]string, maxCandidates+1)}
	for i := range c.Static {
		c.Static[i] = "http://8.8.8.8:8080"
	}
	if _, err := validateConfig(c); err == nil {
		t.Fatal("oversized proxy list was accepted")
	}
	c.Static = c.Static[:maxCandidates]
	if _, err := validateConfig(c); err != nil {
		t.Fatalf("proxy list at the limit was rejected: %v", err)
	}
}

func readProxyConfigFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
