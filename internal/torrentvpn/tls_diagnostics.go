package torrentvpn

import (
	"fmt"
	"net"
	"sync/atomic"
)

// TLSCheckTraffic contains only byte counts and an operation name. No TLS
// records, key material, certificates, or remote addresses are retained.
type TLSCheckTraffic struct {
	SentBytes     int64  `json:"sent_bytes"`
	ReceivedBytes int64  `json:"received_bytes"`
	Phase         string `json:"phase"`
}

type diagnosticTLSConn struct {
	net.Conn
	sent     atomic.Int64
	received atomic.Int64
	pending  atomic.Uint32
	failed   atomic.Uint32
}

func (c *diagnosticTLSConn) Read(p []byte) (int, error) {
	c.failed.Store(0)
	c.pending.Store(1)
	n, err := c.Conn.Read(p)
	c.received.Add(int64(n))
	if err != nil {
		c.failed.Store(1)
	}
	c.pending.Store(0)
	return n, err
}

func (c *diagnosticTLSConn) Write(p []byte) (int, error) {
	c.failed.Store(0)
	c.pending.Store(2)
	n, err := c.Conn.Write(p)
	c.sent.Add(int64(n))
	if err != nil {
		c.failed.Store(2)
	}
	c.pending.Store(0)
	return n, err
}

func (c *diagnosticTLSConn) snapshot(complete bool) *TLSCheckTraffic {
	phase := "handshake"
	if complete {
		phase = "complete"
	} else {
		operation := c.pending.Load()
		if operation == 0 {
			operation = c.failed.Load()
		}
		switch operation {
		case 1:
			phase = "read"
		case 2:
			phase = "write"
		}
	}
	return &TLSCheckTraffic{SentBytes: c.sent.Load(), ReceivedBytes: c.received.Load(), Phase: phase}
}

func (t *TLSCheckTraffic) description() string {
	phase := "обмен TLS"
	switch t.Phase {
	case "read":
		phase = "ожидание ответа сервера"
	case "write":
		phase = "отправка данных серверу"
	}
	return fmt.Sprintf(" Во время TLS передано %d Б, получено %d Б; этап: %s. Счётчики относятся к TCP-соединению и не подтверждают доставку серверу.", t.SentBytes, t.ReceivedBytes, phase)
}
