package torrentvpn

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type diagnosticBufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *diagnosticBufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

type observedComparisonConn struct {
	net.Conn
	beforeWrite func()
	onClose     func()
	closeOnce   sync.Once
}

func (c *observedComparisonConn) Write(p []byte) (int, error) {
	if len(p) > 0 && c.beforeWrite != nil {
		c.beforeWrite()
	}
	return c.Conn.Write(p)
}

func (c *observedComparisonConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

func TestTLSComparisonPinsOriginAndDoesNotReportProductionHealthy(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "silent", true: "partial"}[partial], func(t *testing.T) {
			testTLSComparisonPinnedOrigin(t, partial, false)
		})
	}
}

func TestTLSComparisonPreparesTCPBeforeClientHelloAndHandshakesOverlap(t *testing.T) {
	testTLSComparisonPinnedOrigin(t, false, true)
}

func testTLSComparisonPinnedOrigin(t *testing.T, partial, requireConcurrent bool) {
	t.Helper()
	certificate, roots := diagnosticTestCertificate(t)
	poster := diagnosticPNG(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	primaryHelloSeen := make(chan struct{})
	var firstHelloSent, primaryClosed, comparisonWhilePrimaryPending atomic.Bool
	var connectionsClosed atomic.Int32
	go func() {
		defer close(done)
		var handlers sync.WaitGroup
		defer handlers.Wait()
		for i := 0; i < 2; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func(conn net.Conn) {
				defer handlers.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				reader := bufio.NewReader(conn)
				header, err := reader.Peek(5)
				if err != nil {
					return
				}
				if int(header[3])<<8|int(header[4]) > diagnosticTLSFragmentPayload {
					close(primaryHelloSeen)
					if partial {
						_, _ = conn.Write([]byte{22, 3, 3})
					}
					_, _ = io.Copy(io.Discard, reader)
					return
				}
				if requireConcurrent {
					select {
					case <-primaryHelloSeen:
					case <-time.After(time.Second):
						t.Error("comparison ran without an ordinary ClientHello")
						return
					}
				}
				secured := tls.Server(&diagnosticBufferedConn{Conn: conn, reader: reader}, &tls.Config{
					Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
					GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
						comparisonWhilePrimaryPending.Store(!primaryClosed.Load())
						if hello.ServerName != diagnosticHost || len(hello.SupportedProtos) != 1 || hello.SupportedProtos[0] != "http/1.1" {
							t.Error("comparison changed SNI or ALPN")
						}
						return nil, nil
					},
				})
				if err := secured.Handshake(); err != nil {
					t.Errorf("fragmented TLS rejected: %v", err)
					return
				}
				request, err := http.ReadRequest(bufio.NewReader(secured))
				if err != nil {
					t.Errorf("missing poster request: %v", err)
					return
				}
				defer request.Body.Close()
				if secured.ConnectionState().ServerName != diagnosticHost || request.Host != diagnosticHost || request.URL.Path != diagnosticImagePath {
					t.Error("TLS comparison changed fixed origin/SNI/path")
				}
				if secured.ConnectionState().CurveID != tls.X25519MLKEM768 {
					t.Error("comparison changed the default post-quantum key exchange")
				}
				_, _ = fmt.Fprintf(secured, "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(poster))
				_, _ = secured.Write(poster)
			}(conn)
		}
	}()
	var lookupCalls atomic.Int32
	var dialCalls atomic.Int32
	var mu sync.Mutex
	var destinations []string
	tunnel := &diagnosticTestTunnel{
		stats: WireGuardDiagnostics{MTU: 1200},
		lookup: func(context.Context, string) ([]string, error) {
			lookupCalls.Add(1)
			return []string{"203.0.113.19"}, nil
		},
		dial: func(ctx context.Context, network, destination string) (net.Conn, error) {
			call := dialCalls.Add(1)
			if call == 2 && firstHelloSent.Load() {
				t.Error("comparison TCP was opened only after the ordinary ClientHello")
			}
			mu.Lock()
			destinations = append(destinations, destination)
			mu.Unlock()
			conn, err := (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
			if err != nil {
				return nil, err
			}
			observed := &observedComparisonConn{Conn: conn, onClose: func() {
				connectionsClosed.Add(1)
				if call == 1 {
					primaryClosed.Store(true)
				}
			}}
			if call == 1 {
				observed.beforeWrite = func() { firstHelloSent.Store(true) }
			}
			return observed, nil
		},
	}
	m := newDiagnosticTestManager(t, tunnel)
	options := defaultDiagnosticOptions()
	options.roots = roots
	options.tls = 100 * time.Millisecond
	if requireConcurrent {
		options.tls = 500 * time.Millisecond
	}
	result, err := m.check(context.Background(), options)
	if err != nil || result.OK {
		t.Fatalf("comparison claimed ordinary posters healthy: %v", err)
	}
	assertCheckSteps(t, result, "ok", "ok", "error", "ok")
	if partial && result.Steps[2].TLS.ReceivedBytes != 3 {
		t.Fatal("partial response was not recorded")
	}
	comparison := result.Steps[2].Comparison
	if comparison == nil || comparison.Status != "ok" || !comparison.Fragmented || comparison.Traffic == nil || comparison.Traffic.Phase != "complete" || comparison.Traffic.ReceivedBytes <= 0 {
		t.Fatalf("missing successful comparison: %#v", comparison)
	}
	if requireConcurrent && !comparisonWhilePrimaryPending.Load() {
		t.Fatal("comparison TLS waited for the ordinary handshake to finish")
	}
	if connectionsClosed.Load() != 2 {
		t.Fatal("comparison left an ordinary or speculative connection open")
	}
	if !strings.Contains(result.Message, "только с разбиением") {
		t.Fatal("ordinary failure was concealed")
	}
	if result.WireGuard.MTU != 1200 || !strings.Contains(result.Message, "MTU туннеля: 1200") {
		t.Fatal("applied MTU is missing from the diagnostic result")
	}
	mu.Lock()
	defer mu.Unlock()
	if lookupCalls.Load() != 1 || len(destinations) != 2 || destinations[0] != "203.0.113.19:443" || destinations[1] != destinations[0] {
		t.Fatalf("comparison changed DNS/origin: %v", destinations)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("comparison server did not close")
	}
}

func TestTLSComparisonDoesNotRetryAfterOverallCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	helloSeen := make(chan struct{})
	var helloOnce sync.Once
	go func() {
		defer close(done)
		var handlers sync.WaitGroup
		defer handlers.Wait()
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Add(1)
			go func(conn net.Conn) {
				defer handlers.Done()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				buffer := make([]byte, 4096)
				if _, err := conn.Read(buffer); err != nil {
					return
				}
				helloOnce.Do(func() { close(helloSeen) })
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	var dials atomic.Int32
	var closed atomic.Int32
	tunnel := &diagnosticTestTunnel{
		lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.19"}, nil },
		dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			if err != nil {
				return nil, err
			}
			return &observedComparisonConn{Conn: conn, onClose: func() { closed.Add(1) }}, nil
		},
	}
	m := newDiagnosticTestManager(t, tunnel)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan VPNCheckResult, 1)
	go func() { result, _ := m.Check(ctx); resultCh <- result }()
	select {
	case <-helloSeen:
	case <-time.After(time.Second):
		t.Fatal("TLS did not start before cancellation")
	}
	if dials.Load() != 2 {
		t.Fatalf("both TCP connections must be prepared before either ClientHello: dials=%d", dials.Load())
	}
	cancel()
	var result VPNCheckResult
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop TLS")
	}
	if result.OK || result.Steps[2].Comparison != nil || dials.Load() != 2 || closed.Load() != 2 {
		t.Fatalf("cancelled diagnostic started an extra connection: dials=%d", dials.Load())
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled TLS socket leaked")
	}
}

type deadlineNotificationDelayed struct{ context.Context }

func (deadlineNotificationDelayed) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

func TestTLSComparisonRespectsDeadlineBeforeCancellationNotification(t *testing.T) {
	ctx := deadlineNotificationDelayed{Context: context.Background()}
	if eligibleTLSComparison(ctx, context.DeadlineExceeded, &TLSCheckTraffic{SentBytes: 1527, ReceivedBytes: 1368}) {
		t.Fatal("expired overall deadline allowed another comparison before its cancellation notification")
	}
}
