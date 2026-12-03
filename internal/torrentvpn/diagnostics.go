package torrentvpn

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const diagnosticHost = "image.tmdb.org"
const diagnosticImagePath = "/t/p/w92/gNBiOPEbEPGPTfTIyGDvNQ50m0V.jpg"
const diagnosticMaxImageBytes = 128 << 10

var ErrCheckBusy = errors.New("Проверка VPN уже выполняется. Дождитесь её завершения")

type VPNCheckStep struct {
	ID         string              `json:"id"`
	Status     string              `json:"status"`
	Message    string              `json:"message"`
	DurationMS int64               `json:"duration_ms"`
	TLS        *TLSCheckTraffic    `json:"tls,omitempty"`
	Comparison *TLSCheckComparison `json:"tls_comparison,omitempty"`
}

type WireGuardDiagnostics struct {
	Available       bool       `json:"available"`
	MTU             int        `json:"mtu,omitempty"`
	LastHandshakeAt *time.Time `json:"last_handshake_at,omitempty"`
	RXBytes         uint64     `json:"rx_bytes"`
	TXBytes         uint64     `json:"tx_bytes"`
}

type VPNCheckResult struct {
	CheckedAt       time.Time            `json:"checked_at"`
	ConfigUpdatedAt string               `json:"config_updated_at"`
	OK              bool                 `json:"ok"`
	Message         string               `json:"message"`
	Steps           []VPNCheckStep       `json:"steps"`
	WireGuard       WireGuardDiagnostics `json:"wireguard"`
	UDP             *vpnUDPCheck         `json:"udp,omitempty"`
}

// Optional capabilities keep the normal proxy interface and its fakes small.
type diagnosticResolver interface {
	LookupContextHost(context.Context, string) ([]string, error)
}
type diagnosticWireGuard interface{ WireGuardDiagnostics() WireGuardDiagnostics }

type diagnosticOptions struct {
	overall, connect, tls, http time.Duration
	roots                       *x509.CertPool // Tests may trust a local CA; never set from an API request.
}

func defaultDiagnosticOptions() diagnosticOptions {
	// HTTPS posters use the catalog's standard HTTP transport: its TLS timeout
	// is 10 seconds, in addition to the catalog's 15-second total request limit.
	return diagnosticOptions{overall: 25 * time.Second, connect: 5 * time.Second, tls: 10 * time.Second, http: 8 * time.Second}
}

// Check tests only the currently loaded WireGuard tunnel. It deliberately does
// not use fallbackRouter, public proxies, the host resolver or an origin socket.
func (m *Manager) Check(ctx context.Context) (VPNCheckResult, error) {
	return m.check(ctx, defaultDiagnosticOptions())
}

func (m *Manager) check(parent context.Context, options diagnosticOptions) (result VPNCheckResult, resultErr error) {
	result.CheckedAt = time.Now().UTC()
	for _, id := range []string{"dns", "tcp", "tls", "http"} {
		result.Steps = append(result.Steps, VPNCheckStep{ID: id, Status: "skipped", Message: "Не выполнялась"})
	}
	m.mu.Lock()
	if m.closed {
		result.ConfigUpdatedAt = m.status.UpdatedAt
		result.Message = "Сервис VPN остановлен"
		m.mu.Unlock()
		return result, nil
	}
	if m.checkRunning {
		m.mu.Unlock()
		return result, ErrCheckBusy
	}
	ctx, cancel := context.WithTimeout(parent, min(options.overall, 25*time.Second))
	m.checkRunning = true
	m.checkCancel = cancel
	m.checkWG.Add(1)
	tunnel, status, generation := m.tunnel, m.status, m.generation
	result.ConfigUpdatedAt = status.UpdatedAt
	m.mu.Unlock()
	var udpBefore *vpnUDPSnapshot
	wire, observeUDP := tunnel.(*wireTunnel)
	if observeUDP {
		udpBefore = wire.snapshotUDPCheck()
	}
	defer func() {
		cancel()
		if provider, ok := tunnel.(diagnosticWireGuard); ok {
			result.WireGuard = provider.WireGuardDiagnostics()
		}
		var udp *vpnUDPCheck
		if udpBefore != nil {
			udp = wire.finishUDPCheck(udpBefore, result.WireGuard)
		}
		m.mu.Lock()
		if m.closed {
			result.OK = false
			result.Message = "Сервис VPN остановлен. Проверка прервана"
		} else if m.generation != generation {
			result.OK = false
			result.Message = "Конфиг VPN изменился во время проверки. Запустите проверку заново"
		} else {
			if result.WireGuard.MTU > 0 {
				result.Message += fmt.Sprintf(" MTU туннеля: %d.", result.WireGuard.MTU)
			}
			if udp != nil {
				result.UDP = udp
				result.Message += "\n" + udp.message()
			}
		}
		m.checkRunning = false
		m.checkCancel = nil
		m.mu.Unlock()
		m.checkWG.Done()
	}()
	if tunnel == nil || !status.Configured {
		result.Message = "Сначала загрузите и примените конфиг WireGuard"
		return result, nil
	}
	resolver, ok := tunnel.(diagnosticResolver)
	if !ok {
		result.Message = "Эта версия VPN-сервиса не поддерживает пошаговую проверку"
		return result, nil
	}
	fail := func(index int, started time.Time, err error) {
		result.Steps[index].Status = "error"
		result.Steps[index].DurationMS = time.Since(started).Milliseconds()
		result.Steps[index].Message = diagnosticError(result.Steps[index].ID, err)
		result.Message = "Проверка VPN не пройдена: " + result.Steps[index].Message
	}
	pass := func(index int, started time.Time, message string) {
		result.Steps[index].Status = "ok"
		result.Steps[index].DurationMS = time.Since(started).Milliseconds()
		result.Steps[index].Message = message
	}
	// Production CONNECT has one shared 5-second budget for DNS and TCP. Keep
	// that budget here too; a slower isolated probe must not claim posters work.
	connectionCtx, cancelConnection := context.WithTimeout(ctx, min(options.connect, 5*time.Second))
	defer cancelConnection()
	started := time.Now()
	addresses, err := resolver.LookupContextHost(connectionCtx, diagnosticHost)
	if err != nil {
		fail(0, started, err)
		return result, nil
	}
	if len(addresses) == 0 {
		fail(0, started, errDiagnosticDNS)
		return result, nil
	}
	if err := connectionCtx.Err(); err != nil {
		fail(0, started, err)
		return result, nil
	}
	pass(0, started, "Адрес сервера постеров получен через DNS внутри VPN")
	started = time.Now()
	conn, destination, err := dialDiagnosticAddresses(connectionCtx, tunnel, addresses)
	if err != nil {
		fail(1, started, err)
		return result, nil
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	pass(1, started, "TCP-соединение с сервером постеров установлено через VPN")
	tlsCtx, cancelTLS := context.WithTimeout(ctx, min(options.tls, 10*time.Second))
	defer cancelTLS()
	started = time.Now()
	setDiagnosticDeadline(conn, tlsCtx)
	secured, traffic, _, tlsErr := diagnosticHandshake(tlsCtx, conn, options.roots, false)
	usedFragmentation := false
	if tlsErr != nil {
		fail(2, started, tlsErr)
		result.Steps[2].TLS = traffic
		result.Steps[2].Message += result.Steps[2].TLS.description()
		result.Message = "Проверка VPN не пройдена: " + result.Steps[2].Message
		// A timed-out handshake (including a partial response) is eligible. Retry the SAME CDN IP
		// with the same TLS settings; only plaintext ClientHello record framing
		// changes. A certificate error never triggers this comparison.
		if !eligibleTLSComparison(ctx, tlsErr, traffic) {
			return result, nil
		}
		cancelTLS()
		_ = conn.Close()
		comparison := &TLSCheckComparison{Status: "error"}
		result.Steps[2].Comparison = comparison
		comparisonStarted := time.Now()
		retryCtx, cancelRetry := context.WithTimeout(ctx, 3*time.Second)
		retryConn, retryErr := tunnel.DialContext(retryCtx, "tcp", destination)
		cancelRetry()
		if retryErr != nil {
			comparison.Message = "Не удалось повторно подключиться к тому же серверу для сравнения TLS"
		} else {
			defer retryConn.Close()
			stopRetryClose := context.AfterFunc(ctx, func() { _ = retryConn.Close() })
			defer stopRetryClose()
			fragmentCtx, cancelFragment := context.WithTimeout(ctx, min(options.tls, 7*time.Second))
			var applied bool
			secured, comparison.Traffic, applied, retryErr = diagnosticHandshake(fragmentCtx, retryConn, options.roots, true)
			cancelFragment()
			comparison.Fragmented = applied
			if retryErr != nil {
				comparison.Message = "TLS с разбиением первого сообщения: " + diagnosticError("tls", retryErr)
				var retryTimeout net.Error
				if errors.Is(retryErr, context.DeadlineExceeded) || errors.As(retryErr, &retryTimeout) && retryTimeout.Timeout() {
					comparison.Message = "TLS с разбиением первого сообщения не завершилось за время сравнения (до 7 секунд)"
				}
				comparison.Message += comparison.Traffic.description()
			} else if !applied {
				comparison.Status = "skipped"
				comparison.Message = "Формат первого сообщения TLS не подходит для сравнения с разбиением"
			} else {
				comparison.Status = "ok"
				comparison.Message = fmt.Sprintf("С разбиением первого сообщения TLS соединение установлено, сертификат проверен; параметры шифрования сохранены. Передано %d Б, получено %d Б", comparison.Traffic.SentBytes, comparison.Traffic.ReceivedBytes)
				usedFragmentation = true
			}
		}
		comparison.DurationMS = time.Since(comparisonStarted).Milliseconds()
		result.Steps[2].Message += " Сравнение: " + comparison.Message + "."
		result.Message = "Обычное TLS-соединение не прошло. " + comparison.Message
		if !usedFragmentation {
			return result, nil
		}
	} else {
		pass(2, started, "Защищённое TLS-соединение установлено, сертификат сервера проверен")
		result.Steps[2].TLS = traffic
	}
	httpCtx, cancelHTTP := context.WithTimeout(ctx, min(options.http, 8*time.Second))
	defer cancelHTTP()
	started = time.Now()
	setDiagnosticDeadline(secured, httpCtx)
	request, _ := http.NewRequestWithContext(httpCtx, http.MethodGet, "https://"+diagnosticHost+diagnosticImagePath, nil)
	request.Header.Set("User-Agent", "video_viewer/1.0")
	request.Header.Set("Accept", "image/jpeg,image/png,image/gif")
	request.Close = true
	if err := request.Write(secured); err != nil {
		fail(3, started, err)
		return result, nil
	}
	wireReader := &io.LimitedReader{R: secured, N: diagnosticMaxImageBytes + (32 << 10) + 1}
	reader := bufio.NewReaderSize(wireReader, 16<<10)
	resp, err := http.ReadResponse(reader, request)
	if err != nil {
		fail(3, started, err)
		return result, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(3, started, diagnosticHTTPStatus(resp.StatusCode))
		return result, nil
	}
	if resp.ContentLength > diagnosticMaxImageBytes {
		fail(3, started, errDiagnosticImage)
		return result, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, diagnosticMaxImageBytes+1))
	if err != nil {
		fail(3, started, err)
		return result, nil
	}
	if httpCtx.Err() != nil {
		fail(3, started, httpCtx.Err())
		return result, nil
	}
	contentType, _, headerErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	detected := http.DetectContentType(body)
	if headerErr != nil || contentType != detected || len(body) > diagnosticMaxImageBytes || wireReader.N <= 0 || !validDiagnosticImage(body, detected) {
		fail(3, started, errDiagnosticImage)
		return result, nil
	}
	pass(3, started, "Тестовый постер полностью получен через VPN")
	if usedFragmentation {
		result.Message = "Тестовый постер получен только с разбиением первого TLS-сообщения. Обычное подключение не работает; сравнение не меняет настройки загрузки постеров"
		return result, nil
	}
	result.OK = true
	result.Message = "VPN получил тестовый постер. Настройка POSTER_PROXY_URL в сервисе каталога этой проверкой не проверяется"
	return result, nil
}

func setDiagnosticDeadline(conn net.Conn, ctx context.Context) {
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
}

// Preserve netstack's DNS order and sequential dialing, including IPv6-first
// and its two-second minimum address slice. Reusing resolved answers avoids a
// second DNS lookup consuming the production CONNECT budget twice.
func dialDiagnosticAddresses(ctx context.Context, tunnel networkTunnel, addresses []string) (net.Conn, string, error) {
	var firstErr error
	for i, address := range addresses {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		ip, err := netip.ParseAddr(address)
		if err != nil {
			continue
		}
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, "", context.DeadlineExceeded
		}
		slice := remaining / time.Duration(len(addresses)-i)
		if slice < 2*time.Second {
			slice = min(remaining, 2*time.Second)
		}
		attempt, cancel := context.WithTimeout(ctx, slice)
		destination := net.JoinHostPort(ip.String(), "443")
		conn, err := tunnel.DialContext(attempt, "tcp", destination)
		cancel()
		if err == nil {
			return conn, destination, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = errDiagnosticDNS
	}
	return nil, "", firstErr
}

func (w *wireTunnel) WireGuardDiagnostics() WireGuardDiagnostics {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return WireGuardDiagnostics{}
	}
	state, err := w.dev.IpcGet()
	if err != nil {
		return WireGuardDiagnostics{MTU: w.mtu}
	}
	stats := parseWireGuardDiagnostics(state)
	stats.MTU = w.mtu
	return stats
}

// The raw IPC contains private keys. Whitelist exactly these counters/times;
// do not return the state, endpoint, peer keys or arbitrary IPC fields.
func parseWireGuardDiagnostics(state string) WireGuardDiagnostics {
	var out WireGuardDiagnostics
	var seconds, nanos int64
	for _, line := range strings.Split(state, "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "last_handshake_time_sec":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 {
				seconds = n
				out.Available = true
			}
		case "last_handshake_time_nsec":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil && n >= 0 && n < 1e9 {
				nanos = n
			}
		case "rx_bytes":
			if n, err := strconv.ParseUint(value, 10, 64); err == nil {
				out.RXBytes = n
				out.Available = true
			}
		case "tx_bytes":
			if n, err := strconv.ParseUint(value, 10, 64); err == nil {
				out.TXBytes = n
				out.Available = true
			}
		}
	}
	if seconds > 0 {
		stamp := time.Unix(seconds, nanos).UTC()
		out.LastHandshakeAt = &stamp
	}
	return out
}

var errDiagnosticDNS = errors.New("diagnostic DNS did not return an address")
var errDiagnosticImage = errors.New("diagnostic response is not a bounded complete image")

type diagnosticHTTPStatus int

func (s diagnosticHTTPStatus) Error() string { return "diagnostic HTTP status" }

func validDiagnosticImage(body []byte, contentType string) bool {
	switch contentType {
	case "image/jpeg", "image/png", "image/gif":
	default:
		return false
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil || config.Width < 1 || config.Height < 1 || config.Width > 1024 || config.Height > 1024 {
		return false
	}
	_, _, err = image.Decode(bytes.NewReader(body))
	return err == nil
}

func diagnosticError(stage string, err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) {
		return "Проверка прервана"
	}
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		switch stage {
		case "dns":
			return "DNS внутри VPN не ответил за время подключения (до 5 секунд)"
		case "tcp":
			return "DNS и TCP не уложились в лимит подключения 5 секунд"
		case "tls":
			return "TLS-соединение через VPN не установлено за отведённое время (до 10 секунд)"
		default:
			return "Сервер не передал полный постер за отведённое время"
		}
	}
	var verification *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	if errors.As(err, &verification) || errors.As(err, &unknown) || errors.As(err, &hostname) {
		return "Сертификат сервера не прошёл проверку. Защита TLS не отключалась"
	}
	var httpStatus diagnosticHTTPStatus
	if errors.As(err, &httpStatus) {
		return fmt.Sprintf("Сервер постеров вернул HTTP %d", int(httpStatus))
	}
	if errors.Is(err, errDiagnosticImage) {
		return "Сервер не вернул корректное изображение допустимого размера"
	}
	switch stage {
	case "dns":
		return "Не удалось получить адрес сервера постеров через DNS внутри VPN"
	case "tcp":
		return "Не удалось подключиться к серверу постеров через VPN"
	case "tls":
		return "Не удалось установить защищённое TLS-соединение через VPN"
	default:
		return "Не удалось полностью загрузить тестовый постер через VPN"
	}
}
