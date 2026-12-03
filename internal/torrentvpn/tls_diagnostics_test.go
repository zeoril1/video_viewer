package torrentvpn

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTLSProbeReportsSilentAndPartialResponses(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "silent", true: "partial"}[partial], func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			done := make(chan struct{})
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
				if partial {
					_, _ = conn.Write([]byte{22, 3, 3})
				}
				_, _ = io.Copy(io.Discard, conn)
			}()
			tunnel := &diagnosticTestTunnel{
				lookup: func(context.Context, string) ([]string, error) { return []string{"203.0.113.19"}, nil },
				dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
				},
			}
			m := newDiagnosticTestManager(t, tunnel)
			options := defaultDiagnosticOptions()
			options.tls = 80 * time.Millisecond
			result, err := m.check(context.Background(), options)
			if err != nil || result.OK {
				t.Fatalf("stalled TLS reported healthy: %v", err)
			}
			assertCheckSteps(t, result, "ok", "ok", "error", "skipped")
			traffic := result.Steps[2].TLS
			if traffic == nil || traffic.SentBytes <= 0 || traffic.Phase != "read" {
				t.Fatalf("missing TLS exchange facts: %#v", traffic)
			}
			wantReceived := int64(0)
			if partial {
				wantReceived = 3
			}
			if traffic.ReceivedBytes != wantReceived || !strings.Contains(result.Steps[2].Message, "ожидание ответа сервера") {
				t.Fatalf("wrong response facts: %#v %s", traffic, result.Steps[2].Message)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("TLS socket was not closed")
			}
		})
	}
}

type partialTLSConn struct {
	net.Conn
	writeErr error
}

func (partialTLSConn) Read(p []byte) (int, error) {
	return copy(p, "secret payload"), io.ErrUnexpectedEOF
}
func (c partialTLSConn) Write([]byte) (int, error) { return 2, c.writeErr }

func TestTLSTrafficCountsPartialIOWithoutRetainingPayload(t *testing.T) {
	conn := &diagnosticTLSConn{Conn: partialTLSConn{writeErr: io.ErrShortWrite}}
	buffer := make([]byte, 32)
	_, _ = conn.Read(buffer)
	_, _ = conn.Write(buffer)
	traffic := conn.snapshot(false)
	if traffic.ReceivedBytes != int64(len("secret payload")) || traffic.SentBytes != 2 || traffic.Phase != "write" {
		t.Fatalf("lost partial IO: %#v", traffic)
	}
	encoded, err := json.Marshal(traffic)
	if err != nil || strings.Contains(string(encoded), "secret") {
		t.Fatal("TLS traffic retained payload")
	}
}

func TestTLSProbeDoesNotReuseAnEarlierFailedPhase(t *testing.T) {
	conn := &diagnosticTLSConn{Conn: partialTLSConn{}}
	_, _ = conn.Read(make([]byte, 32))
	if conn.snapshot(false).Phase != "read" {
		t.Fatal("read error was not recorded")
	}
	_, _ = conn.Write([]byte{1, 2})
	if conn.snapshot(false).Phase != "handshake" {
		t.Fatal("successful later IO retained a stale read failure")
	}
}

type timeoutTLSConn struct {
	net.Conn
	readErr, writeErr error
}

func (c timeoutTLSConn) Read([]byte) (int, error)  { return 0, c.readErr }
func (c timeoutTLSConn) Write([]byte) (int, error) { return 0, c.writeErr }

func TestTLSProbePreservesFirstTimeoutBeforeCleanupIO(t *testing.T) {
	timeout := fmt.Errorf("wrapped deadline: %w", os.ErrDeadlineExceeded)
	for _, first := range []string{"read", "write"} {
		t.Run(first, func(t *testing.T) {
			conn := &diagnosticTLSConn{Conn: timeoutTLSConn{readErr: timeout, writeErr: timeout}}
			if first == "read" {
				_, _ = conn.Read(make([]byte, 1))
				_, _ = conn.Write([]byte{1})
			} else {
				_, _ = conn.Write([]byte{1})
				_, _ = conn.Read(make([]byte, 1))
			}
			if conn.snapshot(false).Phase != first {
				t.Fatal("cleanup IO replaced the first timeout phase")
			}
			conn.Conn = partialTLSConn{}
			_, _ = conn.Write([]byte{1, 2})
			if conn.snapshot(false).Phase != first || conn.snapshot(true).Phase != "complete" {
				t.Fatal("later IO erased the timeout or a completed handshake retained it")
			}
		})
	}
}

func TestTLSProbeContextClosePreservesReadBeforeCleanupWrite(t *testing.T) {
	for _, readErr := range []error{io.EOF, io.ErrClosedPipe, net.ErrClosed} {
		t.Run(readErr.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			conn := &diagnosticTLSConn{ctx: ctx, Conn: timeoutTLSConn{readErr: readErr, writeErr: net.ErrClosed}}
			cancel()
			_, _ = conn.Read(make([]byte, 1))
			_, _ = conn.Write([]byte{1})
			if conn.snapshot(false).Phase != "read" || conn.failed.Load() != 2 {
				t.Fatal("context-driven socket closure let cleanup IO replace the primary read failure")
			}
		})
	}
}

type eofTLSConn struct{ net.Conn }

func (eofTLSConn) Read(p []byte) (int, error)  { return copy(p, "record"), io.EOF }
func (eofTLSConn) Write(p []byte) (int, error) { return len(p), nil }

func TestTLSProbePartialEOFDoesNotFreezeALaterSuccessfulAlertPhase(t *testing.T) {
	conn := &diagnosticTLSConn{Conn: eofTLSConn{}}
	_, _ = conn.Read(make([]byte, 32))
	_, _ = conn.Write([]byte{21, 3, 3, 0, 2, 2, 50})
	traffic := conn.snapshot(false)
	if traffic.Phase != "handshake" || traffic.ReceivedBytes != 6 || conn.firstTerminal.Load() != 0 {
		t.Fatal("a complete record returned with EOF was mistaken for a timeout")
	}
}

type partialTLSFlightConn struct {
	net.Conn
	remaining int
	delivered chan struct{}
}

func (c *partialTLSFlightConn) Write(p []byte) (int, error) {
	if size := min(len(p), c.remaining); size > 0 {
		n, err := c.Conn.Write(p[:size])
		c.remaining -= n
		if err != nil || n != size {
			if err == nil {
				err = io.ErrShortWrite
			}
			return n, err
		}
		if c.remaining == 0 && c.delivered != nil {
			close(c.delivered)
		}
	}
	// Emulate a path that loses the rest of the server's TLS flight.
	return len(p), nil
}

type cleanupTLSWriteConn struct {
	net.Conn
	zeroTimeoutWrites atomic.Int32
	zeroFailedWrites  atomic.Int32
}

func (c *cleanupTLSWriteConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n == 0 && err != nil {
		c.zeroFailedWrites.Add(1)
	}
	var networkError net.Error
	if n == 0 && errors.As(err, &networkError) && networkError.Timeout() {
		c.zeroTimeoutWrites.Add(1)
	}
	return n, err
}

func TestTLSProbePartialServerFlightKeepsReadTimeoutBeforeGoCleanupFlush(t *testing.T) {
	certificate, roots := diagnosticTestCertificate(t)
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	serverDone := make(chan error, 1)
	go func() {
		defer serverRaw.Close()
		_ = serverRaw.SetDeadline(time.Now().Add(2 * time.Second))
		// This includes the complete default TLS 1.3 ServerHello and part of
		// the following encrypted records, so the client has queued its CCS.
		flight := &partialTLSFlightConn{Conn: serverRaw, remaining: 1368}
		server := tls.Server(flight, &tls.Config{Certificates: []tls.Certificate{certificate},
			MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
		serverDone <- server.HandshakeContext(ctx)
	}()
	_ = clientRaw.SetDeadline(time.Now().Add(250 * time.Millisecond))
	raw := &cleanupTLSWriteConn{Conn: clientRaw}
	traffic := &diagnosticTLSConn{Conn: raw}
	client := tls.Client(traffic, &tls.Config{ServerName: diagnosticHost, RootCAs: roots,
		MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
	err := client.HandshakeContext(ctx)
	var networkError net.Error
	if !errors.As(err, &networkError) || !networkError.Timeout() {
		t.Fatalf("partial TLS flight did not time out: %v", err)
	}
	result := traffic.snapshot(false)
	if result.ReceivedBytes != 1368 || result.SentBytes <= 0 || result.Phase != "read" {
		t.Fatalf("partial server response lost its primary read failure: %#v", result)
	}
	if raw.zeroTimeoutWrites.Load() == 0 || traffic.failed.Load() != 2 {
		t.Fatal("fixture did not exercise Go TLS cleanup flushing after the read timeout")
	}
	_ = clientRaw.Close()
	select {
	case <-serverDone:
	case <-ctx.Done():
		t.Fatal("partial TLS fixture left a blocked server handshake")
	}
}

func TestTLSProbeContextCancellationPreservesReadBeforeGoCleanupFlush(t *testing.T) {
	certificate, roots := diagnosticTestCertificate(t)
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	delivered := make(chan struct{})
	serverDone := make(chan error, 1)
	go func() {
		defer serverRaw.Close()
		_ = serverRaw.SetDeadline(time.Now().Add(2 * time.Second))
		flight := &partialTLSFlightConn{Conn: serverRaw, remaining: 1368, delivered: delivered}
		server := tls.Server(flight, &tls.Config{Certificates: []tls.Certificate{certificate},
			MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}})
		serverDone <- server.HandshakeContext(ctx)
	}()
	raw := &cleanupTLSWriteConn{Conn: clientRaw}
	type outcome struct {
		traffic *TLSCheckTraffic
		err     error
	}
	clientDone := make(chan outcome, 1)
	go func() {
		_, traffic, _, err := diagnosticHandshake(ctx, raw, roots, false)
		clientDone <- outcome{traffic, err}
	}()
	select {
	case <-delivered:
		// No client socket deadline is set: HandshakeContext's Close must
		// unblock the read, producing EOF/closed rather than a net timeout.
		cancel()
	case <-time.After(time.Second):
		t.Fatal("the server did not deliver the partial TLS flight")
	}
	select {
	case result := <-clientDone:
		if !errors.Is(result.err, context.Canceled) || result.traffic.Phase != "read" || result.traffic.ReceivedBytes != 1368 {
			t.Fatalf("context-driven TLS closure lost the primary read phase: %#v %v", result.traffic, result.err)
		}
		if raw.zeroFailedWrites.Load() == 0 || raw.zeroTimeoutWrites.Load() != 0 {
			t.Fatal("fixture did not reproduce a non-timeout cleanup write after context closure")
		}
	case <-time.After(time.Second):
		t.Fatal("context cancellation left the client handshake blocked")
	}
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("context cancellation left the server handshake blocked")
	}
}

func TestTLSProbeBlockedClientHelloKeepsWriteTimeout(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	_ = clientRaw.SetDeadline(time.Now().Add(80 * time.Millisecond))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	traffic := &diagnosticTLSConn{Conn: clientRaw}
	client := tls.Client(traffic, &tls.Config{ServerName: diagnosticHost, MinVersion: tls.VersionTLS12})
	err := client.HandshakeContext(ctx)
	var networkError net.Error
	if !errors.As(err, &networkError) || !networkError.Timeout() {
		t.Fatalf("blocked ClientHello did not time out: %v", err)
	}
	result := traffic.snapshot(false)
	if result.Phase != "write" || result.SentBytes != 0 || result.ReceivedBytes != 0 {
		t.Fatalf("blocked ClientHello was mistaken for a read failure: %#v", result)
	}
}

func TestTLSProbeDefaultMatchesPosterTransportTimeout(t *testing.T) {
	if defaultDiagnosticOptions().tls != http.DefaultTransport.(*http.Transport).TLSHandshakeTimeout {
		t.Fatal("diagnostic TLS timeout differs from the catalog poster transport")
	}
}
