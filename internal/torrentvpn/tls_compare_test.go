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

func TestTLSComparisonPinsOriginAndDoesNotReportProductionHealthy(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "silent", true: "partial"}[partial], func(t *testing.T) {
			testTLSComparisonPinnedOrigin(t, partial)
		})
	}
}

func testTLSComparisonPinnedOrigin(t *testing.T, partial bool) {
	t.Helper()
	certificate, roots := diagnosticTestCertificate(t)
	poster := diagnosticPNG(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 2; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				reader := bufio.NewReader(conn)
				header, err := reader.Peek(5)
				if err != nil {
					return
				}
				if int(header[3])<<8|int(header[4]) > diagnosticTLSFragmentPayload {
					if partial {
						_, _ = conn.Write([]byte{22, 3, 3})
					}
					_, _ = io.Copy(io.Discard, reader)
					return
				}
				secured := tls.Server(&diagnosticBufferedConn{Conn: conn, reader: reader}, &tls.Config{
					Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12,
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
				_, _ = fmt.Fprintf(secured, "HTTP/1.1 200 OK\r\nContent-Type: image/png\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(poster))
				_, _ = secured.Write(poster)
			}()
		}
	}()
	var lookupCalls atomic.Int32
	var mu sync.Mutex
	var destinations []string
	tunnel := &diagnosticTestTunnel{
		stats: WireGuardDiagnostics{MTU: 1200},
		lookup: func(context.Context, string) ([]string, error) {
			lookupCalls.Add(1)
			return []string{"203.0.113.19"}, nil
		},
		dial: func(ctx context.Context, network, destination string) (net.Conn, error) {
			mu.Lock()
			destinations = append(destinations, destination)
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
		},
	}
	m := newDiagnosticTestManager(t, tunnel)
	options := defaultDiagnosticOptions()
	options.roots = roots
	options.tls = 100 * time.Millisecond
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
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		buffer := make([]byte, 4096)
		if _, err := conn.Read(buffer); err != nil {
			return
		}
		close(helloSeen)
		_, _ = io.Copy(io.Discard, conn)
	}()
	var dials atomic.Int32
	tunnel := &diagnosticTestTunnel{
		lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.19"}, nil },
		dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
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
	cancel()
	var result VPNCheckResult
	select {
	case result = <-resultCh:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop TLS")
	}
	if result.OK || result.Steps[2].Comparison != nil || dials.Load() != 1 {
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
