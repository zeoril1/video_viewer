package proxycheck

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(filepath.Join(t.TempDir(), "proxies.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestManualSettingsPersistWithoutProbing(t *testing.T) {
	m := testManager(t)
	m.dial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("saving or reading settings started a network request")
		return nil, errors.New("unexpected network request")
	}
	want := Config{Enabled: true, Static: []string{"http://8.8.8.8:8080", "socks5://proxy.example:1080"}}
	got, err := m.Replace(Config{Enabled: true, Static: []string{"8.8.8.8:8080", want.Static[1], want.Static[0]}})
	if err != nil || got.Configured != 2 || !reflect.DeepEqual(got.Config, want) {
		t.Fatalf("manual settings did not normalize and deduplicate: %#v, %v", got, err)
	}
	got.Config.Static[0] = "changed"
	if _, err := m.Replace(Config{Enabled: false, Static: []string{"http://127.0.0.1:8080"}}); err == nil {
		t.Fatal("accepted a private proxy endpoint")
	}
	if current := m.Status(); !reflect.DeepEqual(current.Config, want) {
		t.Fatalf("settings unexpectedly changed: %#v", current)
	}
	loaded, err := NewManager(m.path)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	if current := loaded.Status(); !reflect.DeepEqual(current.Config, want) {
		t.Fatalf("saved manual settings did not reload: %#v", current)
	}
}

func TestManualRoutesRotatePastBoundedFailedBatch(t *testing.T) {
	m := testManager(t)
	var dials []string
	m.dial = func(_ context.Context, _, address string) (net.Conn, error) {
		dials = append(dials, address)
		return nil, errors.New("proxy unreachable")
	}
	_, err := m.Replace(Config{Enabled: true, Static: []string{
		"8.8.8.8:8080", "1.1.1.1:8080", "9.9.9.9:8080", "208.67.222.222:8080",
	}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := m.DialContext(context.Background(), "tcp", "example.com:443"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("expected only the configured proxies to be tried: %v", err)
		}
	}
	want := []string{"8.8.8.8:8080", "1.1.1.1:8080", "9.9.9.9:8080", "208.67.222.222:8080", "8.8.8.8:8080", "1.1.1.1:8080"}
	if !reflect.DeepEqual(dials, want) {
		t.Fatalf("manual routes were not tried in bounded batches: %v", dials)
	}
}

func TestDisablingManualRoutesCancelsDialAndPreventsNewRequests(t *testing.T) {
	m := testManager(t)
	dialStarted := make(chan struct{}, 1)
	m.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		dialStarted <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	entries := []string{"http://8.8.8.8:8080"}
	if _, err := m.Replace(Config{Enabled: true, Static: entries}); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		conn, err := m.DialContext(context.Background(), "tcp", "example.com:443")
		if conn != nil {
			_ = conn.Close()
		}
		result <- err
	}()
	select {
	case <-dialStarted:
	case <-time.After(time.Second):
		t.Fatal("manual dial did not start")
	}
	if _, err := m.Replace(Config{Enabled: false, Static: entries}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("obsolete dial returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("old proxy connection survived replacement")
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.RoundTrip(req); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("disabled proxies still handled requests: %v", err)
	}
	select {
	case <-dialStarted:
		t.Fatal("disabled proxy was contacted again")
	default:
	}
}

func TestReplacingManualRoutesDiscardsDetachedHTTPDial(t *testing.T) {
	m := testManager(t)
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	client, peer := net.Pipe()
	defer client.Close()
	defer peer.Close()
	dialResult := make(chan net.Conn, 1)
	m.dial = func(context.Context, string, string) (net.Conn, error) {
		close(started)
		select {
		case conn := <-dialResult:
			return conn, nil // The HTTP transport's dial completes after its settings change.
		case <-release:
			return nil, net.ErrClosed
		}
	}
	if _, err := m.Replace(Config{Enabled: true, Static: []string{"8.8.8.8:8080"}}); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		resp, err := m.RoundTrip(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP proxy dial did not start")
	}
	if _, err := m.Replace(Config{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("obsolete request returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("HTTP request was not canceled on replacement")
	}
	dialResult <- client
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("late dial used a replaced proxy or left it open: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.connections) != 0 {
		t.Fatalf("late dial left %d tracked connections", len(m.connections))
	}
}
