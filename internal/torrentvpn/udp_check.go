package torrentvpn

import (
	"fmt"
	"strings"
	"time"
)

type vpnUDPSnapshot struct {
	wireGuard WireGuardDiagnostics
	reader    udpReaderSnapshot
	network   *namespaceUDPStats
}

type wireGuardTrafficDelta struct {
	RXBytes uint64 `json:"rx_bytes"`
	TXBytes uint64 `json:"tx_bytes"`
}

type vpnUDPCheck struct {
	TunnelStartedAt time.Time              `json:"tunnel_started_at"`
	AddressFamily   string                 `json:"address_family"`
	WireGuard       *wireGuardTrafficDelta `json:"wireguard_traffic,omitempty"`
	Namespace       *namespaceUDPStats     `json:"namespace_udp,omitempty"`
	ActiveReaders   uint64                 `json:"active_readers"`
	ActiveIPv4      uint64                 `json:"active_ipv4_readers"`
	ActiveIPv6      uint64                 `json:"active_ipv6_readers"`
	ReaderStops     uint64                 `json:"reader_stops"`
	ReceiveErrors   uint64                 `json:"receive_errors"`
	LastErrorKind   string                 `json:"last_error_kind,omitempty"`
	LastErrorAt     time.Time              `json:"last_error_at,omitzero"`
	LastStoppedAt   time.Time              `json:"last_stopped_at,omitzero"`
	LastStopFamily  string                 `json:"last_stop_family,omitempty"`
}

func (w *wireTunnel) snapshotUDPCheck() *vpnUDPSnapshot {
	if w.udpObserver == nil {
		return nil
	}
	return &vpnUDPSnapshot{
		wireGuard: w.WireGuardDiagnostics(),
		reader:    w.udpObserver.snapshot(),
		network:   readNamespaceUDP(w.udpIPv6),
	}
}

func (w *wireTunnel) finishUDPCheck(before *vpnUDPSnapshot, after WireGuardDiagnostics) *vpnUDPCheck {
	reader := w.udpObserver.snapshot()
	family := "IPv4"
	if w.udpIPv6 {
		family = "IPv6"
	}
	result := &vpnUDPCheck{
		TunnelStartedAt: w.startedAt,
		AddressFamily:   family,
		Namespace:       namespaceUDPChange(before.network, readNamespaceUDP(w.udpIPv6)),
		ActiveReaders:   reader.ActiveReaders,
		ActiveIPv4:      reader.ActiveIPv4Readers,
		ActiveIPv6:      reader.ActiveIPv6Readers,
		ReaderStops:     reader.StoppedReaders,
		ReceiveErrors:   reader.ReceiveErrors - before.reader.ReceiveErrors,
		LastErrorKind:   reader.LastErrorKind,
		LastErrorAt:     reader.LastErrorAt,
		LastStoppedAt:   reader.LastStoppedAt,
		LastStopFamily:  reader.LastStoppedFamily,
	}
	if before.wireGuard.Available && after.Available && after.RXBytes >= before.wireGuard.RXBytes && after.TXBytes >= before.wireGuard.TXBytes {
		result.WireGuard = &wireGuardTrafficDelta{
			RXBytes: after.RXBytes - before.wireGuard.RXBytes,
			TXBytes: after.TXBytes - before.wireGuard.TXBytes,
		}
	}
	return result
}

func (c *vpnUDPCheck) message() string {
	var lines []string
	if c.WireGuard != nil {
		lines = append(lines, fmt.Sprintf("Счётчики WireGuard за время проверки: получено %d Б, отправлено %d Б. Учтены служебный трафик и параллельные запросы.", c.WireGuard.RXBytes, c.WireGuard.TXBytes))
	}
	if c.Namespace != nil {
		lines = append(lines, fmt.Sprintf("Общие счётчики UDP %s в сетевой среде сервиса за проверку: прочитано %d датаграмм, ошибок приёма %d, переполнений буфера %d.", c.AddressFamily, c.Namespace.Received, c.Namespace.InputErrors, c.Namespace.BufferErrors))
	} else {
		lines = append(lines, "Сетевые счётчики UDP недоступны.")
	}
	reader := fmt.Sprintf("Приём WireGuard: активных обработчиков %d, остановок с запуска %d, ошибок чтения за проверку %d.", c.ActiveReaders, c.ReaderStops, c.ReceiveErrors)
	if c.ActiveIPv4+c.ActiveIPv6 > 0 || c.LastStopFamily != "" {
		reader += fmt.Sprintf(" Активных обработчиков IPv4: %d, IPv6: %d.", c.ActiveIPv4, c.ActiveIPv6)
	}
	if c.LastStopFamily != "" {
		reader += fmt.Sprintf(" Последняя остановка: %s (%s UTC).", c.LastStopFamily, c.LastStoppedAt.UTC().Format("15:04:05"))
	}
	if !c.LastErrorAt.IsZero() {
		label := "ошибка ввода-вывода"
		switch c.LastErrorKind {
		case "timeout":
			label = "тайм-аут"
		case "temporary":
			label = "временная сетевая ошибка"
		case "network":
			label = "сетевая ошибка"
		}
		reader += fmt.Sprintf(" Последняя ошибка чтения: %s (%s UTC).", label, c.LastErrorAt.UTC().Format("15:04:05"))
	}
	lines = append(lines, reader)
	lines = append(lines, "Запуск туннеля: "+c.TunnelStartedAt.UTC().Format("02.01.2006 15:04:05")+" UTC.")
	return strings.Join(lines, " ")
}
