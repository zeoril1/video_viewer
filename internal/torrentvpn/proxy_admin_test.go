package torrentvpn

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zeoril1/video_viewer/internal/proxycheck"
)

func TestProxyAdminConfigurationAccessAndManualList(t *testing.T) {
	auth := authServer(t)
	manager := newManager(filepath.Join(t.TempDir(), "wg0.conf"), func(tunnelConfig) (networkTunnel, error) { return &fakeTunnel{}, nil })
	defer manager.Close()
	path := filepath.Join(t.TempDir(), "proxies.json")
	pool, err := proxycheck.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Replace(proxycheck.Config{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	router := NewFallbackRouter(manager, pool)
	handler := NewControlHandler(manager, auth.URL, ProxyControlOptions{Pool: pool, Router: router})
	request := func(method, path, body, cookie, origin, site string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://kino.test"+path, strings.NewReader(body))
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "video_viewer_session", Value: cookie})
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	for _, endpoint := range []struct{ method, path string }{{"GET", "/api/admin/proxies"}, {"PUT", "/api/admin/proxies"}} {
		for _, cookie := range []string{"", "user"} {
			w := request(endpoint.method, endpoint.path, `{}`, cookie, "http://kino.test", "same-origin")
			want := 401
			if cookie == "user" {
				want = 403
			}
			if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unauthorized %s %s: status=%d", endpoint.method, endpoint.path, w.Code)
			}
		}
	}
	if w := request("PUT", "/api/admin/proxies", `{}`, "admin", "https://other.test", ""); w.Code != 403 {
		t.Fatalf("cross-origin configuration accepted: %d", w.Code)
	}
	if w := request("PUT", "/api/admin/proxies", `{}`, "admin", "", "cross-site"); w.Code != 403 {
		t.Fatalf("cross-site configuration accepted: %d", w.Code)
	}
	for _, body := range []string{`{"enabled":true,"unknown":1}`, `{} {}`, `{"enabled":`, strings.Repeat("x", 65<<10),
		`{"enabled":true,"static":[]}` + strings.Repeat(" ", 65<<10),
		`{"enabled":true,"sources":[]}`, `{"max_latency_ms":750}`, `{"enabled":true,"static":["http://[broken:8080"]}`} {
		if w := request("PUT", "/api/admin/proxies", body, "admin", "http://kino.test", ""); w.Code != 400 {
			t.Fatalf("invalid proxy settings accepted: %d", w.Code)
		}
	}
	w := request("GET", "/api/admin/proxies", "", "admin", "", "")
	var status proxyAdminStatus
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &status) != nil ||
		status.ActiveRoute != "unavailable" || status.Configured != 0 || status.Config.Enabled {
		t.Fatalf("disabled/unconfigured status=%d %s", w.Code, w.Body.String())
	}
	assertManualProxyStatusFields(t, w.Body.Bytes())
	// Saving and reloading a manual address does not perform a connectivity check.
	w = request("PUT", "/api/admin/proxies", `{"enabled":true,"static":["proxy.example.com:3128"]}`, "admin", "http://kino.test", "")
	if w.Code != 200 {
		t.Fatalf("save manual settings: %d %s", w.Code, w.Body.String())
	}
	if json.Unmarshal(w.Body.Bytes(), &status) != nil || status.Configured != 1 || status.ActiveRoute != "proxy" ||
		len(status.Config.Static) != 1 || status.Config.Static[0] != "http://proxy.example.com:3128" {
		t.Fatalf("manual address did not become a configured fallback: %s", w.Body.String())
	}
	assertManualProxyStatusFields(t, w.Body.Bytes())
	for _, path := range []string{"/api/admin/proxies/refresh", "/api/admin/proxies/check"} {
		if w := request("POST", path, "", "admin", "http://kino.test", ""); w.Code != http.StatusNotFound {
			t.Fatalf("removed check route %s still exists: %d", path, w.Code)
		}
	}
	reloaded, err := proxycheck.NewManager(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	if saved := reloaded.Status(); !saved.Config.Enabled || saved.Configured != 1 || len(saved.Config.Static) != 1 ||
		saved.Config.Static[0] != "http://proxy.example.com:3128" {
		t.Fatal("admin settings were not persisted")
	}
	w = request("PUT", "/api/admin/proxies", `{"enabled":false,"static":["proxy.example.com:3128"]}`, "admin", "http://kino.test", "")
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil || status.ActiveRoute != "unavailable" || status.Configured != 1 {
		t.Fatalf("disabled fallback lost its manual configuration: %s", w.Body.String())
	}
	if _, err := manager.Replace("wg0.conf", testConfig()); err != nil {
		t.Fatal(err)
	}
	w = request("GET", "/api/admin/proxies", "", "admin", "", "")
	if json.Unmarshal(w.Body.Bytes(), &status) != nil || status.ActiveRoute != "vpn" || !status.VPNConfigured {
		t.Fatalf("configured VPN is not preferred: %s", w.Body.String())
	}
}

func assertManualProxyStatusFields(t *testing.T, data []byte) {
	t.Helper()
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil || len(fields) != 4 {
		t.Fatalf("proxy status contains unexpected health or schedule fields: %s", data)
	}
	for _, key := range []string{"config", "configured", "active_route", "vpn_configured"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing manual proxy status field %s", key)
		}
	}
	var config map[string]json.RawMessage
	if json.Unmarshal(fields["config"], &config) != nil || len(config) != 2 || config["enabled"] == nil || config["static"] == nil {
		t.Fatalf("proxy configuration still exposes removed source/check options: %s", fields["config"])
	}
}

type delayedProxyAdminRoute struct{}

func (delayedProxyAdminRoute) VPNStatus() (bool, time.Time) {
	return true, time.Now().Add(time.Hour)
}

func TestProxyAdminRouteMeansConfiguredPriority(t *testing.T) {
	manager := newManager(filepath.Join(t.TempDir(), "wg0.conf"), func(tunnelConfig) (networkTunnel, error) { return &fakeTunnel{}, nil })
	defer manager.Close()
	if _, err := manager.Replace("wg0.conf", testConfig()); err != nil {
		t.Fatal(err)
	}
	pool, err := proxycheck.NewManager(filepath.Join(t.TempDir(), "proxies.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Replace(proxycheck.Config{Enabled: true, Static: []string{"proxy.example.com:3128"}}); err != nil {
		t.Fatal(err)
	}
	status := (ProxyControlOptions{Pool: pool, Router: delayedProxyAdminRoute{}}).status(manager)
	if status.ActiveRoute != "vpn" || !status.VPNConfigured || status.Configured != 1 {
		t.Fatalf("temporary connection cooldown was mistaken for a configured priority change: %+v", status)
	}
}
