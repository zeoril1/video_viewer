package torrentvpn

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"time"
)

// Comparison is a diagnostic experiment, never a change to the download path.
type TLSCheckComparison struct {
	Status     string           `json:"status"`
	Message    string           `json:"message"`
	DurationMS int64            `json:"duration_ms"`
	Fragmented bool             `json:"fragmented"`
	Traffic    *TLSCheckTraffic `json:"traffic,omitempty"`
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
