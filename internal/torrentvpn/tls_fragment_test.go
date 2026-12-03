package torrentvpn

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

type fragmentTestConn struct {
	net.Conn
	writes [][]byte
	write  func([]byte) (int, error)
}

func (c *fragmentTestConn) Write(p []byte) (int, error) {
	c.writes = append(c.writes, bytes.Clone(p))
	if c.write != nil {
		return c.write(p)
	}
	return len(p), nil
}

func fragmentTestHello(payloadLen int) []byte {
	p := make([]byte, payloadLen+5)
	p[0], p[1], p[2] = 22, 3, 1
	p[3], p[4] = byte(payloadLen>>8), byte(payloadLen)
	if payloadLen >= 4 {
		bodyLen := payloadLen - 4
		p[5], p[6], p[7], p[8] = 1, byte(bodyLen>>16), byte(bodyLen>>8), byte(bodyLen)
		for i := 9; i < len(p); i++ {
			p[i] = byte(i * 17)
		}
	}
	return p
}

func TestTLSFragmentPreservesHandshakeAndVersionWithBoundedRecords(t *testing.T) {
	for _, payloadLen := range []int{513, 1024, 1500, diagnosticTLSMaxPlaintext} {
		for _, version := range []byte{1, 3} {
			original := fragmentTestHello(payloadLen)
			original[2] = version
			before := bytes.Clone(original)
			base := &fragmentTestConn{}
			traffic := &diagnosticTLSConn{Conn: base}
			conn := &diagnosticTLSFragmentConn{Conn: traffic}
			n, err := conn.Write(original)
			if err != nil || n != len(original) || !conn.Fragmented() || !bytes.Equal(original, before) {
				t.Fatalf("fragment Write failed or changed input: n=%d err=%v", n, err)
			}
			if len(base.writes) != (payloadLen+511)/512 {
				t.Fatal("each fragment must use a separate bounded Write")
			}
			var reconstructed []byte
			records := 0
			for _, wire := range base.writes {
				if len(wire) < 5 || wire[0] != 22 || wire[1] != 3 || wire[2] != version {
					t.Fatal("TLS record type/version changed")
				}
				size := int(wire[3])<<8 | int(wire[4])
				if size <= 0 || size > 512 || size+5 != len(wire) {
					t.Fatal("invalid or oversized fragment record")
				}
				reconstructed = append(reconstructed, wire[5:5+size]...)
				records++
			}
			if !bytes.Equal(reconstructed, original[5:]) || records != (payloadLen+511)/512 {
				t.Fatal("ClientHello handshake bytes changed")
			}
			wantWire := int64(len(original) + 5*(records-1))
			if traffic.snapshot(false).SentBytes != wantWire {
				t.Fatal("counters below rewriter did not count actual wire headers")
			}
		}
	}
}

func TestTLSFragmentLeavesCoalescedTailAndAllLaterRecordsUntouched(t *testing.T) {
	hello := fragmentTestHello(1500)
	ccs := []byte{20, 3, 3, 0, 1, 1}
	encrypted := []byte{23, 3, 3, 0, 4, 1, 2, 3, 4}
	tail := append(bytes.Clone(ccs), encrypted...)
	p := append(bytes.Clone(hello), tail...)
	base := &fragmentTestConn{}
	conn := &diagnosticTLSFragmentConn{Conn: base}
	if n, err := conn.Write(p); n != len(p) || err != nil || !conn.Fragmented() {
		t.Fatalf("coalesced write failed: %d %v", n, err)
	}
	if len(base.writes) != 4 || !bytes.Equal(base.writes[3], tail) {
		t.Fatal("coalesced tail was copied into or changed by TLS fragments")
	}
	for _, later := range [][]byte{ccs, encrypted, hello} {
		if n, err := conn.Write(later); n != len(later) || err != nil || !bytes.Equal(base.writes[len(base.writes)-1], later) {
			t.Fatal("a later CCS, encrypted record or repeated ClientHello was rewritten")
		}
	}
}

func TestTLSFragmentUnsupportedFirstWritePassesThroughWithoutRetryingLaterHello(t *testing.T) {
	hello := fragmentTestHello(1500)
	change := func(index int, value byte) []byte { p := bytes.Clone(hello); p[index] = value; return p }
	for name, input := range map[string][]byte{
		"empty": {}, "short header": {22, 3, 1}, "CCS": change(0, 20), "encrypted": change(0, 23),
		"other version": change(1, 2), "server hello": change(5, 2), "truncated": hello[:len(hello)-1],
		"wrong handshake length": change(8, hello[8]-1), "oversized": fragmentTestHello((16 << 10) + 1),
		"already small": fragmentTestHello(512), "empty handshake": fragmentTestHello(0),
	} {
		t.Run(name, func(t *testing.T) {
			base := &fragmentTestConn{}
			conn := &diagnosticTLSFragmentConn{Conn: base}
			if n, err := conn.Write(input); n != len(input) || err != nil || conn.Fragmented() || !bytes.Equal(base.writes[0], input) {
				t.Fatal("unsupported first write was not passed through")
			}
			if _, err := conn.Write(hello); err != nil || conn.Fragmented() || !bytes.Equal(base.writes[1], hello) {
				t.Fatal("later ClientHello was retried/reframed")
			}
		})
	}
}

func TestTLSFragmentPartialExpandedWritesReturnOnlyConsumedInputAndNeverRetry(t *testing.T) {
	hello := fragmentTestHello(1500)
	broken := errors.New("write failed")
	for fragment, recordLen := range []int{517, 517, 481} {
		for _, partial := range []int{0, 2, 5, 6, recordLen - 1, recordLen} {
			for _, writeErr := range []error{nil, broken} {
				base := &fragmentTestConn{}
				base.write = func(p []byte) (int, error) {
					if len(base.writes)-1 == fragment {
						return partial, writeErr
					}
					return len(p), nil
				}
				conn := &diagnosticTLSFragmentConn{Conn: base}
				n, err := conn.Write(hello)
				wantErr, wantCalls := writeErr, fragment+1
				wantOriginal := partial
				if fragment > 0 {
					wantOriginal = 5 + 512*fragment + max(0, partial-5)
				}
				if partial < recordLen && wantErr == nil {
					wantErr = io.ErrShortWrite
				}
				complete := partial == recordLen && writeErr == nil
				if complete {
					wantOriginal, wantCalls = len(hello), 3
				}
				if n != wantOriginal || !errors.Is(err, wantErr) || len(base.writes) != wantCalls || conn.Fragmented() != complete {
					t.Fatalf("fragment=%d wire=%d: input=%d want=%d err=%v want=%v calls=%d", fragment, partial, n, wantOriginal, err, wantErr, len(base.writes))
				}
			}
		}
	}
}

func TestTLSFragmentFailureDoesNotWriteTailAndTailShortWritesArePropagated(t *testing.T) {
	hello := fragmentTestHello(1500)
	p := append(bytes.Clone(hello), 20, 3, 3, 0, 1, 1)
	broken := errors.New("write failed")
	base := &fragmentTestConn{write: func([]byte) (int, error) { return 100, broken }}
	conn := &diagnosticTLSFragmentConn{Conn: base}
	if n, err := conn.Write(p); n != 100 || !errors.Is(err, broken) || len(base.writes) != 1 || conn.Fragmented() {
		t.Fatal("fragment failure retried or wrote the coalesced tail")
	}
	base = &fragmentTestConn{}
	base.write = func(wire []byte) (int, error) {
		if len(base.writes) <= 3 {
			return len(wire), nil
		}
		return 2, broken
	}
	conn = &diagnosticTLSFragmentConn{Conn: base}
	if n, err := conn.Write(p); n != len(hello)+2 || !errors.Is(err, broken) || len(base.writes) != 4 || conn.Fragmented() {
		t.Fatal("tail failure was retried, lost or reported as a complete original write")
	}
}

func TestTLSFragmentVerifiedLocalHandshakeRetainsDefaultPostQuantumExchange(t *testing.T) {
	certificate, roots := diagnosticTestCertificate(t)
	for _, trusted := range []bool{true, false} {
		t.Run(map[bool]string{true: "verified", false: "untrusted certificate rejected"}[trusted], func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			serverDone := make(chan error, 1)
			go func() {
				raw, err := listener.Accept()
				if err != nil {
					serverDone <- err
					return
				}
				defer raw.Close()
				_ = raw.SetDeadline(deadline)
				server := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
				serverDone <- server.HandshakeContext(ctx)
			}()
			clientRaw, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer clientRaw.Close()
			_ = clientRaw.SetDeadline(deadline)
			conn := &diagnosticTLSFragmentConn{Conn: clientRaw}
			config := &tls.Config{ServerName: diagnosticHost, RootCAs: roots, MinVersion: tls.VersionTLS12}
			if !trusted {
				config.RootCAs = x509.NewCertPool()
			}
			client := tls.Client(conn, config)
			err = client.HandshakeContext(ctx)
			if !trusted {
				var verification *tls.CertificateVerificationError
				if !errors.As(err, &verification) {
					t.Fatalf("untrusted certificate was not rejected: %v", err)
				}
			} else {
				state := client.ConnectionState()
				if err != nil || !state.HandshakeComplete || len(state.VerifiedChains) == 0 || state.CurveID != tls.X25519MLKEM768 {
					t.Fatalf("verified default PQ handshake changed: err=%v curve=%v verified=%d", err, state.CurveID, len(state.VerifiedChains))
				}
			}
			if !conn.Fragmented() || config.InsecureSkipVerify || config.CurvePreferences != nil {
				t.Fatal("fragmentation was not exercised or changed TLS security configuration")
			}
			select {
			case serverErr := <-serverDone:
				if trusted && serverErr != nil {
					t.Fatal(serverErr)
				}
			case <-ctx.Done():
				t.Fatal("local TLS handshake did not terminate")
			}
		})
	}
}

func TestTLSFragmentBlockedWriteIsCancelledAndDoesNotClaimCompleteFragmentation(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()
	conn := &diagnosticTLSFragmentConn{Conn: clientRaw}
	client := tls.Client(conn, &tls.Config{ServerName: diagnosticHost, MinVersion: tls.VersionTLS12})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := client.HandshakeContext(ctx); err == nil || time.Since(started) > time.Second || conn.Fragmented() {
		t.Fatal("blocked fragmented write was not cancelled or claimed success")
	}
}
