package torrentvpn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Comparison is a diagnostic experiment, never a change to the download path.
type TLSCheckComparison struct {
	Status        string           `json:"status"`
	Message       string           `json:"message"`
	DurationMS    int64            `json:"duration_ms"`
	Fragmented    bool             `json:"fragmented"`
	Traffic       *TLSCheckTraffic `json:"traffic,omitempty"`
	TCPConnected  bool             `json:"tcp_connected"`
	TCPDurationMS int64            `json:"tcp_duration_ms"`
}

const diagnosticComparisonDialTimeout = 750 * time.Millisecond

type tlsComparisonResult struct {
	check      *TLSCheckComparison
	connection *tls.Conn
}

// Start both handshakes only after the second socket has had a chance to
// connect. Opening it after the primary timeout would compare different
// network conditions when the tunnel stops passing new connections.
func startTLSComparison(ctx context.Context, tunnel networkTunnel, destination string, options diagnosticOptions) (<-chan tlsComparisonResult, func()) {
	started := time.Now()
	result := make(chan tlsComparisonResult, 1)
	check := &TLSCheckComparison{Status: "error"}
	dialCtx, cancelDial := context.WithTimeout(ctx, min(options.connect, diagnosticComparisonDialTimeout))
	conn, err := tunnel.DialContext(dialCtx, "tcp", destination)
	cancelDial()
	check.TCPDurationMS = time.Since(started).Milliseconds()
	if err != nil {
		check.DurationMS = check.TCPDurationMS
		check.Message = fmt.Sprintf("TCP для сравнения не установился до начала TLS (%d мс)", check.TCPDurationMS)
		result <- tlsComparisonResult{check: check}
		close(result)
		return result, func() {}
	}
	check.TCPConnected = true
	probeCtx, cancelProbe := context.WithTimeout(ctx, min(options.tls, 10*time.Second))
	go func() {
		defer close(result)
		defer cancelProbe()
		secured, traffic, applied, err := diagnosticHandshake(probeCtx, conn, options.roots, true)
		check.DurationMS = time.Since(started).Milliseconds()
		check.Traffic = traffic
		check.Fragmented = applied
		switch {
		case err != nil:
			check.Message = "TLS с разбиением первого сообщения: " + diagnosticError("tls", err) + traffic.description()
		case !applied:
			check.Status = "skipped"
			check.Message = "Формат первого сообщения TLS не подходит для сравнения с разбиением"
		default:
			check.Status = "ok"
			check.Message = fmt.Sprintf("TLS с разбиением прошёл при параллельной проверке. Сертификат проверен. Передано %d Б, получено %d Б", traffic.SentBytes, traffic.ReceivedBytes)
		}
		check.Message = fmt.Sprintf("TCP для сравнения установлен за %d мс. ", check.TCPDurationMS) + check.Message
		if check.Status != "ok" {
			_ = conn.Close()
			secured = nil
		}
		result <- tlsComparisonResult{check: check, connection: secured}
	}()
	return result, sync.OnceFunc(func() {
		cancelProbe()
		_ = conn.Close()
		// Wait for the diagnostic worker to finish before returning. The
		// buffered result also permits cleanup when the caller did not use it.
		for range result {
		}
	})
}

func diagnosticHandshake(ctx context.Context, conn net.Conn, roots *x509.CertPool, fragment bool) (*tls.Conn, *TLSCheckTraffic, bool, error) {
	setDiagnosticDeadline(conn, ctx)
	traffic := &diagnosticTLSConn{Conn: conn, ctx: ctx}
	var connection net.Conn = traffic
	var framed *diagnosticTLSFragmentConn
	if fragment {
		framed = &diagnosticTLSFragmentConn{Conn: traffic}
		connection = framed
	}
	secured := tls.Client(connection, &tls.Config{ServerName: diagnosticHost, RootCAs: roots, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	err := secured.HandshakeContext(ctx)
	return secured, traffic.snapshot(err == nil), framed != nil && framed.Fragmented(), err
}

func eligibleTLSComparison(ctx context.Context, err error, traffic *TLSCheckTraffic) bool {
	if ctx.Err() != nil || traffic == nil || traffic.SentBytes <= 0 {
		return false
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return false
	}
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}
