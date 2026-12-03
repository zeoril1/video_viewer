package torrentvpn

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
)

const diagnosticTLSFragmentPayload = 512
const diagnosticTLSMaxPlaintext = 16 << 10

// diagnosticTLSFragmentConn changes only the record framing of a complete
// ClientHello in the first Write. It does not change the handshake bytes or TLS
// configuration. Place traffic counters below this wrapper to count wire bytes.
type diagnosticTLSFragmentConn struct {
	net.Conn
	writeMu    sync.Mutex
	attempted  bool
	fragmented atomic.Bool
}

// Fragmented reports a completely successful first Write using smaller records.
func (c *diagnosticTLSFragmentConn) Fragmented() bool { return c.fragmented.Load() }

func (c *diagnosticTLSFragmentConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.attempted {
		return c.Conn.Write(p)
	}
	c.attempted = true
	if len(p) < 9 || p[0] != 22 || p[1] != 3 || p[5] != 1 {
		return c.Conn.Write(p)
	}
	payloadLen := int(p[3])<<8 | int(p[4])
	helloLen := int(p[6])<<16 | int(p[7])<<8 | int(p[8])
	if payloadLen <= diagnosticTLSFragmentPayload || payloadLen > diagnosticTLSMaxPlaintext ||
		payloadLen+5 > len(p) || helloLen+4 != payloadLen {
		return c.Conn.Write(p)
	}

	// Separate bounded Writes give the TCP stack a chance to send smaller
	// packets. TCP may still coalesce them; no packet-size guarantee is made.
	// Only this call's scratch record retains payload bytes, never the wrapper.
	var record [5 + diagnosticTLSFragmentPayload]byte
	copy(record[:3], p[:3])
	originalWritten := 0
	for offset := 0; offset < payloadLen; {
		size := min(diagnosticTLSFragmentPayload, payloadLen-offset)
		record[3], record[4] = byte(size>>8), byte(size)
		copy(record[5:], p[5+offset:5+offset+size])
		n, err := c.Conn.Write(record[:5+size])
		if n < 0 || n > 5+size {
			if err == nil {
				err = io.ErrShortWrite
			}
			return originalWritten, err
		}
		if offset == 0 {
			originalWritten += n
		} else {
			originalWritten += max(0, n-5)
		}
		if n != 5+size || err != nil {
			if err == nil {
				err = io.ErrShortWrite
			}
			return originalWritten, err
		}
		offset += size
	}
	recordLen := payloadLen + 5
	if len(p) > recordLen {
		n, err := c.Conn.Write(p[recordLen:])
		if n < 0 || n > len(p)-recordLen {
			if err == nil {
				err = io.ErrShortWrite
			}
			return recordLen, err
		}
		if n != len(p)-recordLen || err != nil {
			if err == nil {
				err = io.ErrShortWrite
			}
			return recordLen + n, err
		}
	}
	c.fragmented.Store(true)
	return len(p), nil
}
