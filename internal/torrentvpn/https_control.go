package torrentvpn

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const httpsControlHost = "www.google.com"
const httpsControlPath = "/generate_204"
const httpsControlMaxHeaders = 16 << 10

// HTTPSControlResult contains only fixed stage labels, sanitized messages and
// TLS byte counts. Response headers/content and resolved addresses are omitted.
type HTTPSControlResult struct {
	Stage      string           `json:"stage"`
	OK         bool             `json:"ok"`
	Message    string           `json:"message"`
	TLS        *TLSCheckTraffic `json:"tls,omitempty"`
	DurationMS int64            `json:"duration_ms"`
}

type preparedHTTPSControl struct {
	conn      net.Conn
	started   time.Time
	closeOnce sync.Once
	runOnce   atomic.Bool
}

// prepareHTTPSControl resolves and connects only through the supplied tunnel.
// DNS and TCP share one short budget; no URL or host comes from an API request.
func prepareHTTPSControl(ctx context.Context, tunnel networkTunnel, resolver diagnosticResolver, options diagnosticOptions) (*preparedHTTPSControl, HTTPSControlResult) {
	started := time.Now()
	failure := func(stage string, err error) (*preparedHTTPSControl, HTTPSControlResult) {
		return nil, HTTPSControlResult{Stage: stage, Message: httpsControlError(stage, err), DurationMS: time.Since(started).Milliseconds()}
	}
	if resolver == nil || tunnel == nil {
		return failure("dns", nil)
	}
	connectCtx, cancel := context.WithTimeout(ctx, min(options.connect, 1500*time.Millisecond))
	defer cancel()
	addresses, err := resolver.LookupContextHost(connectCtx, httpsControlHost)
	if err != nil || len(addresses) == 0 || connectCtx.Err() != nil {
		if err == nil {
			err = connectCtx.Err()
		}
		return failure("dns", err)
	}
	conn, _, err := dialDiagnosticAddresses(connectCtx, tunnel, addresses)
	if err != nil || conn == nil {
		return failure("tcp", err)
	}
	if err := connectCtx.Err(); err != nil {
		_ = conn.Close()
		return failure("tcp", err)
	}
	return &preparedHTTPSControl{conn: conn, started: started}, HTTPSControlResult{Stage: "tcp",
		Message: "TCP-соединение с контрольным HTTPS-сервером подготовлено", DurationMS: time.Since(started).Milliseconds()}
}

func (p *preparedHTTPSControl) Close() {
	if p != nil && p.conn != nil {
		p.closeOnce.Do(func() { _ = p.conn.Close() })
	}
}

// run checks a certificate-verified HTTPS response independently of the poster
// path. The caller's overall context remains the outer bound for every stage.
func (p *preparedHTTPSControl) run(ctx context.Context, options diagnosticOptions) (result HTTPSControlResult) {
	result.Stage = "tls"
	if p == nil || p.conn == nil || !p.runOnce.CompareAndSwap(false, true) {
		result.Message = "Контрольное HTTPS-соединение не подготовлено или уже использовано"
		return result
	}
	defer p.Close()
	defer func() { result.DurationMS = time.Since(p.started).Milliseconds() }()
	stopClose := context.AfterFunc(ctx, p.Close)
	defer stopClose()

	tlsCtx, cancelTLS := context.WithTimeout(ctx, min(options.tls, 10*time.Second))
	defer cancelTLS()
	setDiagnosticDeadline(p.conn, tlsCtx)
	traffic := &diagnosticTLSConn{Conn: p.conn, ctx: tlsCtx}
	secured := tls.Client(traffic, &tls.Config{ServerName: httpsControlHost, RootCAs: options.roots,
		MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	if err := secured.HandshakeContext(tlsCtx); err != nil {
		result.TLS = traffic.snapshot(false)
		result.Message = httpsControlError("tls", err) + result.TLS.description()
		return result
	}
	result.TLS = traffic.snapshot(true)
	result.Stage = "http"
	httpCtx, cancelHTTP := context.WithTimeout(ctx, min(options.http, 2*time.Second))
	defer cancelHTTP()
	setDiagnosticDeadline(secured, httpCtx)
	request, _ := http.NewRequestWithContext(httpCtx, http.MethodGet, "https://"+httpsControlHost+httpsControlPath, nil)
	request.Header.Set("User-Agent", "video_viewer/1.0")
	request.Close = true
	if err := request.Write(secured); err != nil {
		result.Message = httpsControlError("http", err)
		return result
	}
	// ReadResponse must not allocate unbounded headers or retain response data.
	limited := &io.LimitedReader{R: secured, N: httpsControlMaxHeaders + 1}
	response, err := http.ReadResponse(bufio.NewReader(limited), request)
	if err != nil || limited.N <= 0 || httpCtx.Err() != nil {
		p.Close()
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			err = httpCtx.Err()
		}
		result.Message = httpsControlError("http", err)
		return result
	}
	// Closing the connection before Body avoids draining a non-204 body.
	p.Close()
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		result.Message = fmt.Sprintf("Контрольный HTTPS-сервер вернул HTTP %d вместо 204", response.StatusCode)
		return result
	}
	result.OK = true
	result.Message = "Контрольный HTTPS-сервер доступен через VPN: сертификат проверен, получен HTTP 204"
	return result
}

func httpsControlError(stage string, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return "Контрольная HTTPS-проверка прервана"
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return map[string]string{"dns": "DNS контрольного HTTPS-сервера не ответил вовремя",
			"tcp":  "TCP-соединение с контрольным HTTPS-сервером не установлено вовремя",
			"tls":  "TLS контрольного HTTPS-сервера не завершилось вовремя",
			"http": "Контрольный HTTPS-сервер не передал HTTP-ответ вовремя"}[stage]
	}
	var verification *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	if errors.As(err, &verification) || errors.As(err, &unknown) || errors.As(err, &hostname) {
		return "Сертификат контрольного HTTPS-сервера не прошёл проверку"
	}
	return map[string]string{"dns": "Не удалось получить адрес контрольного HTTPS-сервера через DNS внутри VPN",
		"tcp":  "Не удалось подключиться к контрольному HTTPS-серверу через VPN",
		"tls":  "Не удалось установить защищённое соединение с контрольным HTTPS-сервером",
		"http": "Контрольный HTTPS-сервер не вернул корректный HTTP-ответ допустимого размера"}[stage]
}
