package torrentvpn

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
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

func TestTLSProbeDefaultMatchesPosterTransportTimeout(t *testing.T) {
	if defaultDiagnosticOptions().tls != http.DefaultTransport.(*http.Transport).TLSHandshakeTimeout {
		t.Fatal("diagnostic TLS timeout differs from the catalog poster transport")
	}
}
