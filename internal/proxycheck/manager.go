package proxycheck

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/zeoril1/video_viewer/internal/vless"
)

const routeAttemptTimeout = 3 * time.Second
const routeTotalTimeout = 8 * time.Second
const maxRouteAttempts = 3

var ErrUnavailable = errors.New("Не удалось подключиться через заданные прокси")

type Status struct {
	Config     Config `json:"config"`
	Configured int    `json:"configured"`
}
type Manager struct {
	path         string
	update       sync.Mutex
	mu           sync.Mutex
	config       Config
	closed       bool
	generation   uint64
	cursor       int
	ctx          context.Context
	cancel       context.CancelFunc
	configCtx    context.Context
	configCancel context.CancelFunc
	closeOnce    sync.Once
	wg           sync.WaitGroup
	transports   map[string]*http.Transport
	connections  map[*managedConn]struct{}
	// Local test seams. Production endpoints always use public DNS pinning.
	dial           dialFunc
	lookup         lookupFunc
	tlsConfig      *tls.Config
	vless          vlessNetwork
	attemptTimeout time.Duration
}

func NewManager(path string) (*Manager, error) {
	ctx, cancel := context.WithCancel(context.Background())
	configCtx, configCancel := context.WithCancel(ctx)
	m := &Manager{path: path, ctx: ctx, cancel: cancel, configCtx: configCtx, configCancel: configCancel,
		config: DefaultConfig(), dial: dialPublic, lookup: net.DefaultResolver.LookupNetIP, vless: vless.NewPool(), attemptTimeout: routeAttemptTimeout,
		transports: make(map[string]*http.Transport), connections: make(map[*managedConn]struct{})}
	if strings.TrimSpace(path) == "" {
		m.config = Config{Static: []string{}}
		return m, errors.New("Не задан путь к настройкам резервных прокси")
	}
	c, err := readConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		m.config = Config{Static: []string{}}
		return m, errors.New("Не удалось прочитать настройки резервных прокси; сохраните их заново в админке")
	}
	m.config = c
	return m, nil
}
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Status{Config: copyConfig(m.config), Configured: len(m.config.Static)}
}
func (m *Manager) Replace(c Config) (Status, error) {
	c, err := validateConfig(c)
	if err != nil {
		return m.Status(), err
	}
	m.update.Lock()
	defer m.update.Unlock()
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return m.Status(), net.ErrClosed
	}
	m.mu.Unlock()
	if err := saveConfig(m.path, c); err != nil {
		return m.Status(), errors.New("Не удалось сохранить настройки резервных прокси")
	}
	m.mu.Lock()
	m.configCancel()
	m.configCtx, m.configCancel = context.WithCancel(m.ctx)
	m.generation++
	m.config, m.cursor = c, 0
	transports, connections := m.detachConnectionsLocked()
	m.mu.Unlock()
	closeDetached(transports, connections)
	return m.Status(), nil
}
func (m *Manager) detachConnectionsLocked() ([]*http.Transport, []*managedConn) {
	transports := make([]*http.Transport, 0, len(m.transports))
	for _, transport := range m.transports {
		transports = append(transports, transport)
	}
	m.transports = make(map[string]*http.Transport)
	connections := make([]*managedConn, 0, len(m.connections))
	for connection := range m.connections {
		connections = append(connections, connection)
	}
	return transports, connections
}
func closeDetached(transports []*http.Transport, connections []*managedConn) {
	for _, transport := range transports {
		transport.CloseIdleConnections()
	}
	for _, connection := range connections {
		_ = connection.Close()
	}
}
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.update.Lock()
		m.mu.Lock()
		m.closed = true
		m.cancel()
		m.configCancel()
		transports, connections := m.detachConnectionsLocked()
		m.mu.Unlock()
		m.update.Unlock()
		closeDetached(transports, connections)
		m.vless.Close()
		m.wg.Wait()
	})
}
func (m *Manager) operation(parent context.Context) (context.Context, context.CancelFunc, []string, int, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !m.config.Enabled || len(m.config.Static) == 0 {
		return nil, nil, nil, 0, 0, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(m.configCtx, cancel)
	cleanup := func() { stop(); cancel() }
	start := m.cursor % len(m.config.Static)
	entries := append([]string{}, m.config.Static[start:]...)
	entries = append(entries, m.config.Static[:start]...)
	m.wg.Add(1)
	return ctx, cleanup, entries, start, m.generation, nil
}

// Continue beyond a failed bounded group on the next use. A successful entry
// stays first until it fails or the user replaces/reorders the manual list.
func (m *Manager) used(generation uint64, index int, success bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.generation != generation || m.closed || len(m.config.Static) == 0 {
		return
	}
	if !success {
		index++
	}
	m.cursor = index % len(m.config.Static)
}
func (m *Manager) transport(raw string, generation uint64) (*http.Transport, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || !m.config.Enabled || m.generation != generation {
		return nil, ErrUnavailable
	}
	if transport := m.transports[raw]; transport != nil {
		return transport, nil
	}
	transport := m.proxyTransport(raw, generation, m.configCtx)
	m.transports[raw] = transport
	return transport, nil
}

type responseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b responseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.cancel()
	}
	return n, err
}
func (b responseBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

func (m *Manager) RoundTrip(r *http.Request) (response *http.Response, resultErr error) {
	defer func() {
		if resultErr != nil && r != nil && r.Body != nil {
			_ = r.Body.Close()
		}
	}()
	if !requestDestination(r) {
		return nil, errors.New("Адрес назначения прокси недопустим")
	}
	ctx, cleanup, entries, start, generation, err := m.operation(r.Context())
	if err != nil {
		return nil, err
	}
	defer m.wg.Done()
	keepBody := false
	defer func() {
		if !keepBody {
			cleanup()
		}
	}()
	deadline := time.Now().Add(routeTotalTimeout)
	replayable := (r.Method == http.MethodGet || r.Method == http.MethodHead) && (r.Body == nil || r.Body == http.NoBody || r.GetBody != nil)
	for i, raw := range entries[:min(maxRouteAttempts, len(entries))] {
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		if i > 0 && !replayable {
			break
		}
		request := r.Clone(ctx)
		if i > 0 && r.Body != nil && r.Body != http.NoBody {
			request.Body, err = r.GetBody()
			if err != nil {
				return nil, errors.New("Не удалось повторно открыть тело запроса")
			}
		}
		transport, err := m.transport(raw, generation)
		if err != nil {
			if i > 0 && request.Body != nil {
				_ = request.Body.Close()
			}
			break
		}
		attempt, cancel := context.WithCancel(ctx)
		expired := make(chan struct{})
		timer := time.AfterFunc(min(m.attemptTimeout, time.Until(deadline)), func() { cancel(); close(expired) })
		resp, requestErr := transport.RoundTrip(request.WithContext(attempt))
		if !timer.Stop() {
			<-expired
		}
		if requestErr == nil && attempt.Err() == nil && resp.StatusCode != http.StatusProxyAuthRequired {
			m.used(generation, start+i, true)
			resp.Body = responseBody{ReadCloser: resp.Body, cancel: func() { cancel(); cleanup() }}
			keepBody = true
			return resp, nil
		}
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(ctx.Err(), context.Canceled) {
			m.used(generation, start+i, false)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	return nil, ErrUnavailable
}
func (m *Manager) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if (network != "tcp" && network != "tcp4" && network != "tcp6") || !validDestination(address) {
		return nil, errors.New("Адрес назначения прокси недопустим")
	}
	opCtx, cleanup, entries, start, generation, err := m.operation(ctx)
	if err != nil {
		return nil, err
	}
	defer m.wg.Done()
	defer cleanup()
	deadline := time.Now().Add(routeTotalTimeout)
	for i, raw := range entries[:min(maxRouteAttempts, len(entries))] {
		if opCtx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		attempt, cancel := context.WithTimeout(opCtx, min(m.attemptTimeout, time.Until(deadline)))
		connection, err := m.openManualTunnel(attempt, raw, network, address, generation)
		cancel()
		if err == nil {
			m.mu.Lock()
			stale := m.closed || m.generation != generation
			m.mu.Unlock()
			if stale {
				_ = connection.Close()
				return nil, ErrUnavailable
			}
			m.used(generation, start+i, true)
			return connection, nil
		}
		if !errors.Is(opCtx.Err(), context.Canceled) {
			m.used(generation, start+i, false)
		}
		if opCtx.Err() != nil {
			break
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, ErrUnavailable
}

type managedConn struct {
	net.Conn
	owner *Manager
	once  sync.Once
}

func (m *Manager) track(connection net.Conn, generation uint64) (net.Conn, error) {
	m.mu.Lock()
	if m.closed || m.generation != generation {
		m.mu.Unlock()
		_ = connection.Close()
		return nil, net.ErrClosed
	}
	tracked := &managedConn{Conn: connection, owner: m}
	m.connections[tracked] = struct{}{}
	m.mu.Unlock()
	return tracked, nil
}
func (c *managedConn) Close() error {
	var err error
	c.once.Do(func() {
		c.owner.mu.Lock()
		delete(c.owner.connections, c)
		c.owner.mu.Unlock()
		err = c.Conn.Close()
	})
	return err
}
