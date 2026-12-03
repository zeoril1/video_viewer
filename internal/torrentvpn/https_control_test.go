package torrentvpn

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func httpsControlTestCertificate(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: host}, DNSNames: []string{host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, roots
}

func httpsControlTestNetwork(t *testing.T, certificateHost string, handler http.Handler) (*diagnosticTestTunnel, *x509.CertPool) {
	t.Helper()
	certificate, roots := httpsControlTestCertificate(t, certificateHost)
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	network := &diagnosticTestTunnel{
		lookup: func(_ context.Context, host string) ([]string, error) {
			if host != "www.google.com" {
				t.Errorf("non-fixed control DNS target: %s", host)
			}
			return []string{"203.0.113.45"}, nil
		},
		dial: func(ctx context.Context, network, destination string) (net.Conn, error) {
			if network != "tcp" || destination != "203.0.113.45:443" {
				t.Errorf("control did not use numeric in-tunnel TCP443: %s %s", network, destination)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}
	return network, roots
}

func TestHTTPSControlVerifiedFixedRequestThroughSuppliedNetwork(t *testing.T) {
	var requests atomic.Int32
	network, roots := httpsControlTestNetwork(t, httpsControlHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.Host != "www.google.com" || r.URL.Path != "/generate_204" || r.URL.RawQuery != "" ||
			r.TLS == nil || r.TLS.ServerName != "www.google.com" || r.TLS.CurveID != tls.X25519MLKEM768 {
			t.Error("control changed fixed target, verified TLS SNI or default key exchange")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	options := defaultDiagnosticOptions()
	options.roots = roots
	prepared, initial := prepareHTTPSControl(t.Context(), network, network, options)
	if prepared == nil || initial.OK || initial.Stage != "tcp" {
		t.Fatalf("connection preparation incorrectly reported HTTPS result: %#v", initial)
	}
	defer prepared.Close()
	result := prepared.run(t.Context(), options)
	if !result.OK || result.Stage != "http" || result.TLS == nil || result.TLS.Phase != "complete" || result.TLS.SentBytes <= 0 ||
		result.TLS.ReceivedBytes <= 0 || requests.Load() != 1 || network.roundTrips.Load() != 0 {
		t.Fatalf("verified control failed or used another transport: %#v", result)
	}
	if second := prepared.run(t.Context(), options); second.OK || requests.Load() != 1 {
		t.Fatal("prepared connection was reused")
	}
}

func TestHTTPSControlPreparationFailuresAreSanitized(t *testing.T) {
	for _, stage := range []string{"dns", "empty DNS", "tcp"} {
		t.Run(stage, func(t *testing.T) {
			network := &diagnosticTestTunnel{
				lookup: func(context.Context, string) ([]string, error) {
					if stage == "dns" {
						return nil, errors.New("secret endpoint=203.0.113.45")
					}
					if stage == "empty DNS" {
						return nil, nil
					}
					return []string{"203.0.113.45"}, nil
				},
				dial: func(context.Context, string, string) (net.Conn, error) {
					return nil, errors.New("secret PrivateKey=test 203.0.113.45")
				},
			}
			prepared, result := prepareHTTPSControl(t.Context(), network, network, defaultDiagnosticOptions())
			wantStage := "dns"
			if stage == "tcp" {
				wantStage = "tcp"
			}
			encoded, _ := json.Marshal(result)
			if prepared != nil || result.OK || result.Stage != wantStage || result.Message == "" || strings.Contains(string(encoded), "secret") ||
				strings.Contains(string(encoded), "PrivateKey") || strings.Contains(string(encoded), "203.0.113.45") {
				t.Fatalf("wrong or unsanitized control failure: %s", encoded)
			}
		})
	}
}

type httpsControlCloseConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *httpsControlCloseConn) Close() error { c.closed.Add(1); return nil }

func TestHTTPSControlSharesAndCapsConnectionBudgetAndClosesUnusedSocket(t *testing.T) {
	conn := &httpsControlCloseConn{}
	var dnsDeadline time.Time
	network := &diagnosticTestTunnel{
		lookup: func(ctx context.Context, _ string) ([]string, error) {
			var ok bool
			dnsDeadline, ok = ctx.Deadline()
			if !ok || time.Until(dnsDeadline) > 1500*time.Millisecond {
				t.Error("control preparation did not cap its DNS+TCP budget")
			}
			return []string{"203.0.113.45"}, nil
		},
		dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			deadline, _ := ctx.Deadline()
			if deadline.After(dnsDeadline) {
				t.Error("TCP received a new connection budget")
			}
			return conn, nil
		},
	}
	prepared, result := prepareHTTPSControl(t.Context(), network, network, defaultDiagnosticOptions())
	if prepared == nil || result.OK {
		t.Fatal("control connection not prepared")
	}
	prepared.Close()
	prepared.Close()
	if conn.closed.Load() != 1 {
		t.Fatal("unused prepared connection was not closed exactly once")
	}
	options := defaultDiagnosticOptions()
	options.connect = 70 * time.Millisecond
	network.lookup = func(context.Context, string) ([]string, error) {
		time.Sleep(20 * time.Millisecond)
		return []string{"203.0.113.45"}, nil
	}
	network.dial = func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
	started := time.Now()
	prepared, result = prepareHTTPSControl(t.Context(), network, network, options)
	if prepared != nil || result.Stage != "tcp" || time.Since(started) > 400*time.Millisecond {
		t.Fatal("DNS and TCP did not share the shorter test budget")
	}
}

func TestHTTPSControlRejectsUntrustedAndWrongHostnameCertificates(t *testing.T) {
	for _, trusted := range []bool{true, false} {
		t.Run(map[bool]string{true: "wrong hostname", false: "untrusted CA"}[trusted], func(t *testing.T) {
			certificateHost := httpsControlHost
			if trusted {
				certificateHost = "wrong.example"
			}
			var requests atomic.Int32
			network, roots := httpsControlTestNetwork(t, certificateHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			options := defaultDiagnosticOptions()
			options.roots = roots
			if !trusted {
				options.roots = x509.NewCertPool()
			}
			prepared, _ := prepareHTTPSControl(t.Context(), network, network, options)
			if prepared == nil {
				t.Fatal("could not prepare local control")
			}
			result := prepared.run(t.Context(), options)
			if result.OK || result.Stage != "tls" || !strings.Contains(result.Message, "Сертификат") || result.TLS == nil || requests.Load() != 0 {
				t.Fatalf("certificate verification was bypassed: %#v", result)
			}
		})
	}
}

func TestHTTPSControlRejectsRedirectsUnexpectedStatusAndOversizedHeadersWithoutContent(t *testing.T) {
	for _, sample := range []string{"redirect", "status", "large headers"} {
		t.Run(sample, func(t *testing.T) {
			var requests atomic.Int32
			network, roots := httpsControlTestNetwork(t, httpsControlHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch sample {
				case "redirect":
					w.Header().Set("Location", "https://secret.example/private")
					w.WriteHeader(http.StatusFound)
				case "status":
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "secret response content")
				default:
					w.Header().Set("X-Large", strings.Repeat("secret", (17<<10)/6))
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			options := defaultDiagnosticOptions()
			options.roots = roots
			prepared, _ := prepareHTTPSControl(t.Context(), network, network, options)
			if prepared == nil {
				t.Fatal("could not prepare local control")
			}
			result := prepared.run(t.Context(), options)
			encoded, _ := json.Marshal(result)
			if result.OK || result.Stage != "http" || requests.Load() != 1 || strings.Contains(string(encoded), "secret") || strings.Contains(string(encoded), "203.0.113.45") {
				t.Fatalf("wrong, redirected or unsanitized HTTP control result: %s", encoded)
			}
		})
	}
}

func TestHTTPSControlHTTPAndParentCancellationRemainBounded(t *testing.T) {
	network, roots := httpsControlTestNetwork(t, httpsControlHost, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	options := defaultDiagnosticOptions()
	options.roots = roots
	options.http = 60 * time.Millisecond
	prepared, _ := prepareHTTPSControl(t.Context(), network, network, options)
	if prepared == nil {
		t.Fatal("could not prepare local control")
	}
	started := time.Now()
	result := prepared.run(t.Context(), options)
	if result.OK || result.Stage != "http" || time.Since(started) > time.Second {
		t.Fatal("HTTP control did not stop at its deadline")
	}

	client, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	prepared = &preparedHTTPSControl{conn: client, started: time.Now()}
	result = prepared.run(ctx, defaultDiagnosticOptions())
	if result.OK || result.Stage != "tls" || result.TLS == nil || time.Since(prepared.started) > time.Second {
		t.Fatal("blocked TLS control was not cancelled")
	}
	if _, err := peer.Write([]byte{1}); err == nil {
		t.Fatal("cancelled control left its socket open")
	}
}
