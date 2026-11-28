package vless

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
)

type fakeEngine struct {
	mu     sync.Mutex
	peers  []net.Conn
	closed atomic.Bool
}

func (e *fakeEngine) Dial(context.Context, xnet.Destination) (net.Conn, error) {
	a, b := net.Pipe()
	e.mu.Lock()
	e.peers = append(e.peers, b)
	e.mu.Unlock()
	return a, nil
}
func (e *fakeEngine) Close() error {
	e.closed.Store(true)
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, peer := range e.peers {
		peer.Close()
	}
	return nil
}

func fakePool(t *testing.T) *Pool {
	t.Helper()
	p := NewPool()
	t.Cleanup(p.Close)
	p.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
	}
	p.open = func(context.Context, Profile, netip.Addr) (engine, error) { return &fakeEngine{}, nil }
	return p
}

func TestPoolPublicDNSPinningAndPrivateRejection(t *testing.T) {
	p := fakePool(t)
	var opened atomic.Int32
	p.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("192.168.1.1")}, nil
	}
	p.open = func(context.Context, Profile, netip.Addr) (engine, error) { opened.Add(1); return &fakeEngine{}, nil }
	if conn, err := p.DialContext(context.Background(), testURI(""), "tcp", "example.com:443"); err == nil {
		conn.Close()
		t.Fatal("mixed public/private DNS was accepted")
	}
	if opened.Load() != 0 {
		t.Fatal("private DNS reached runtime")
	}
	p.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.9")}, nil
	}
	p.open = func(_ context.Context, _ Profile, ip netip.Addr) (engine, error) {
		if ip.String() != "9.9.9.9" {
			t.Error("runtime endpoint was not DNS-pinned")
		}
		return &fakeEngine{}, nil
	}
	conn, err := p.DialContext(context.Background(), testURI(""), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestBoundedCacheBusyActiveConnectionsAndIdleEviction(t *testing.T) {
	p := fakePool(t)
	var runtimes []*fakeEngine
	p.open = func(context.Context, Profile, netip.Addr) (engine, error) {
		e := &fakeEngine{}
		runtimes = append(runtimes, e)
		return e, nil
	}
	var conns []net.Conn
	for i := 0; i < maxEngines; i++ {
		raw := fmt.Sprintf("vless://%s@8.8.8.8:%d?security=tls", testID, 1000+i)
		conn, err := p.DialContext(context.Background(), raw, "tcp", "example.com:443")
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	if conn, err := p.DialContext(context.Background(), testURI(""), "tcp", "example.com:443"); !errors.Is(err, ErrBusy) {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("busy capacity error %v", err)
	}
	for _, e := range runtimes {
		if e.closed.Load() {
			t.Fatal("an active engine was evicted")
		}
	}
	conns[0].Close()
	conn, err := p.DialContext(context.Background(), testURI(""), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if !runtimes[0].closed.Load() || len(p.entries) != maxEngines {
		t.Fatal("idle engine was not evicted at the cache bound")
	}
	p.Close()
	p.Close()
	for _, e := range runtimes {
		if !e.closed.Load() {
			t.Fatal("Close leaked an engine")
		}
	}
	if len(p.connections) != 0 {
		t.Fatal("Close leaked active tracked connections")
	}
}

func TestCacheIgnoresDisplayNameAndCancelledBuildsRecover(t *testing.T) {
	p := fakePool(t)
	var builds atomic.Int32
	p.open = func(context.Context, Profile, netip.Addr) (engine, error) { builds.Add(1); return &fakeEngine{}, nil }
	a, err := p.DialContext(context.Background(), testURI("#One"), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	b, err := p.DialContext(context.Background(), testURI("#Two"), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	b.Close()
	if builds.Load() != 1 {
		t.Fatal("display-name fragments created duplicate engines")
	}
	p2 := fakePool(t)
	entered := make(chan struct{})
	p2.resolve = func(ctx context.Context, _ string) ([]netip.Addr, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := p2.DialContext(ctx, testURI(""), "tcp", "example.com:443"); done <- err }()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled creation returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled creation hung")
	}
	p2.Close()
}
