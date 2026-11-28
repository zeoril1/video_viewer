package vless

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"sync"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
)

var ErrBusy = errors.New("Все VLESS-соединения заняты; повторите проверку позже")

const maxEngines = 24

type poolEntry struct {
	ready         chan struct{}
	engine        engine
	err           error
	refs          int
	used, created time.Time
	cancel        context.CancelFunc
}

type Pool struct {
	mu          sync.Mutex
	entries     map[[32]byte]*poolEntry
	connections map[*pooledConn]struct{}
	closed      bool
	closeDone   chan struct{}
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	resolve     func(context.Context, string) ([]netip.Addr, error)
	open        func(context.Context, Profile, netip.Addr) (engine, error)
}

func NewPool() *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{entries: map[[32]byte]*poolEntry{}, connections: map[*pooledConn]struct{}{}, closeDone: make(chan struct{}), ctx: ctx, cancel: cancel, resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}, open: openEngine}
}

func (p *Pool) acquire(ctx context.Context, profile Profile) (*poolEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	identity, _ := url.Parse(profile.URI)
	identity.Fragment = ""
	key := sha256.Sum256([]byte(identity.String()))
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, net.ErrClosed
	}
	entry := p.entries[key]
	var closeEngine engine
	if entry != nil && entry.refs == 0 && time.Since(entry.created) > 5*time.Minute {
		select {
		case <-entry.ready:
			delete(p.entries, key)
			closeEngine = entry.engine
			entry = nil
		default:
		}
	}
	if entry == nil {
		if len(p.entries) >= maxEngines {
			var oldest *poolEntry
			var oldestKey [32]byte
			for k, e := range p.entries {
				if e.refs != 0 {
					continue
				}
				select {
				case <-e.ready:
					if oldest == nil || e.used.Before(oldest.used) {
						oldest, oldestKey = e, k
					}
				default:
				}
			}
			if oldest == nil {
				p.mu.Unlock()
				if closeEngine != nil {
					_ = closeEngine.Close()
				}
				return nil, ErrBusy
			}
			delete(p.entries, oldestKey)
			closeEngine = oldest.engine
		}
		buildCtx, cancel := context.WithTimeout(p.ctx, 8*time.Second)
		entry = &poolEntry{ready: make(chan struct{}), created: time.Now(), cancel: cancel}
		p.entries[key] = entry
		p.wg.Add(1)
		go p.build(buildCtx, key, entry, profile)
	}
	entry.refs++
	entry.used = time.Now()
	p.mu.Unlock()
	if closeEngine != nil {
		_ = closeEngine.Close()
	}
	select {
	case <-entry.ready:
		if entry.err != nil {
			p.release(entry)
			return nil, entry.err
		}
		if ctx.Err() != nil {
			p.release(entry)
			return nil, ctx.Err()
		}
		return entry, nil
	case <-ctx.Done():
		p.release(entry)
		return nil, ctx.Err()
	case <-p.ctx.Done():
		p.release(entry)
		return nil, net.ErrClosed
	}
}

func (p *Pool) build(ctx context.Context, key [32]byte, entry *poolEntry, profile Profile) {
	defer p.wg.Done()
	defer entry.cancel()
	ips, err := p.resolve(ctx, profile.host)
	if err == nil && len(ips) == 0 {
		err = errors.New("VLESS-сервер не найден в DNS")
	}
	if err == nil {
		for _, ip := range ips {
			if !publicIP(ip) {
				err = errors.New("VLESS DNS содержит приватный или служебный адрес")
				break
			}
		}
	}
	var runtime engine
	if err == nil {
		ip := ips[0].Unmap()
		for _, candidate := range ips {
			if candidate.Is4() {
				ip = candidate
				break
			}
		}
		runtime, err = p.open(ctx, profile, ip)
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = errors.New("Не удалось проверить или запустить VLESS-сервер")
	}
	p.mu.Lock()
	if p.closed || ctx.Err() != nil || p.entries[key] != entry {
		if err == nil {
			err = net.ErrClosed
		}
	}
	entry.err = err
	if err == nil {
		entry.engine = runtime
	} else {
		if p.entries[key] == entry {
			delete(p.entries, key)
		}
	}
	close(entry.ready)
	p.mu.Unlock()
	if err != nil && runtime != nil {
		_ = runtime.Close()
	}
}

func (p *Pool) release(entry *poolEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry.refs--
	entry.used = time.Now()
	if entry.refs == 0 {
		select {
		case <-entry.ready:
		default:
			entry.cancel()
			for key, current := range p.entries {
				if current == entry {
					delete(p.entries, key)
					break
				}
			}
		}
	}
}

func (p *Pool) DialContext(ctx context.Context, rawURI, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errors.New("VLESS поддерживает только TCP-соединения")
	}
	host, portText, err := net.SplitHostPort(address)
	if err != nil || !publicHost(host) {
		return nil, errors.New("Недопустимый адрес назначения VLESS")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("Недопустимый порт назначения VLESS")
	}
	profile, err := Parse(rawURI)
	if err != nil {
		return nil, err
	}
	entry, err := p.acquire(ctx, profile)
	if err != nil {
		return nil, err
	}
	lifetime, cancelLifetime := context.WithCancel(p.ctx)
	stopCaller := context.AfterFunc(ctx, cancelLifetime)
	conn, err := entry.engine.Dial(lifetime, xnet.TCPDestination(xnet.ParseAddress(host), xnet.Port(port)))
	stopped := stopCaller()
	if !stopped || ctx.Err() != nil {
		if conn != nil {
			_ = conn.Close()
		}
		cancelLifetime()
		p.release(entry)
		return nil, ctx.Err()
	}
	if err != nil {
		cancelLifetime()
		p.release(entry)
		return nil, errors.New("Не удалось открыть VLESS-туннель")
	}
	wrapped := &pooledConn{Conn: conn, pool: p, entry: entry, cancel: cancelLifetime}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = conn.Close()
		cancelLifetime()
		p.release(entry)
		return nil, net.ErrClosed
	}
	p.connections[wrapped] = struct{}{}
	p.mu.Unlock()
	return wrapped, nil
}

func (p *Pool) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		<-p.closeDone
		return
	}
	p.closed = true
	p.cancel()
	var connections []*pooledConn
	for conn := range p.connections {
		connections = append(connections, conn)
	}
	var engines []engine
	for _, entry := range p.entries {
		entry.cancel()
		if entry.engine != nil {
			engines = append(engines, entry.engine)
		}
	}
	p.entries = map[[32]byte]*poolEntry{}
	p.mu.Unlock()
	for _, conn := range connections {
		_ = conn.Close()
	}
	for _, runtime := range engines {
		_ = runtime.Close()
	}
	p.wg.Wait()
	close(p.closeDone)
}

type pooledConn struct {
	net.Conn
	pool   *Pool
	entry  *poolEntry
	once   sync.Once
	cancel context.CancelFunc
}

func (c *pooledConn) Close() error {
	var err error
	c.once.Do(func() {
		c.cancel()
		err = c.Conn.Close()
		c.pool.mu.Lock()
		delete(c.pool.connections, c)
		c.pool.mu.Unlock()
		c.pool.release(c.entry)
	})
	return err
}
