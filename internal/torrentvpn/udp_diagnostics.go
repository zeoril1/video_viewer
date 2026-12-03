package torrentvpn

import (
	"errors"
	"net"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/device"
)

// udpReaderSnapshot describes the stock WireGuard receive routines, not
// authenticated peer traffic. A stopped reader may be a normal bind close or
// reopen; an error alone does not establish that its receive routine stopped.
type udpReaderSnapshot struct {
	ActiveReaders     uint64
	ActiveIPv4Readers uint64
	ActiveIPv6Readers uint64
	StartedReaders    uint64
	StoppedReaders    uint64
	ReceiveErrors     uint64
	LastErrorKind     string
	LastErrorAt       time.Time
	LastStoppedAt     time.Time
	LastStoppedFamily string
}

// wireUDPObserver consumes only these three fixed messages from the pinned
// WireGuard receive loop. It neither formats nor retains arbitrary log data.
// Keeping the original Bind is important: WireGuard's Linux sticky-route
// listener depends on its concrete *conn.StdNetBind type.
type wireUDPObserver struct {
	mu    sync.Mutex
	state udpReaderSnapshot
}

func (o *wireUDPObserver) logger() *device.Logger {
	if o == nil {
		return &device.Logger{Verbosef: device.DiscardLogf, Errorf: device.DiscardLogf}
	}
	return &device.Logger{Verbosef: o.verbosef, Errorf: device.DiscardLogf}
}

func (o *wireUDPObserver) snapshot() udpReaderSnapshot {
	if o == nil {
		return udpReaderSnapshot{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state
}

func (o *wireUDPObserver) verbosef(format string, args ...any) {
	if o == nil {
		return
	}
	switch format {
	case "Routine: receive incoming %s - started", "Routine: receive incoming %s - stopped":
		if len(args) != 1 || !validUDPReaderName(args[0]) {
			return
		}
		o.mu.Lock()
		defer o.mu.Unlock()
		if format == "Routine: receive incoming %s - started" {
			o.state.StartedReaders++
			o.state.ActiveReaders++
			if args[0] == "v4" {
				o.state.ActiveIPv4Readers++
			} else if args[0] == "v6" {
				o.state.ActiveIPv6Readers++
			}
		} else {
			o.state.StoppedReaders++
			if o.state.ActiveReaders > 0 {
				o.state.ActiveReaders--
			}
			o.state.LastStoppedAt = time.Now().UTC()
			o.state.LastStoppedFamily = ""
			if args[0] == "v4" {
				o.state.LastStoppedFamily = "IPv4"
				if o.state.ActiveIPv4Readers > 0 {
					o.state.ActiveIPv4Readers--
				}
			} else if args[0] == "v6" {
				o.state.LastStoppedFamily = "IPv6"
				if o.state.ActiveIPv6Readers > 0 {
					o.state.ActiveIPv6Readers--
				}
			}
		}
	case "Failed to receive %s packet: %v":
		if len(args) != 2 || !validUDPReaderName(args[0]) {
			return
		}
		err, ok := args[1].(error)
		if !ok || err == nil || errors.Is(err, net.ErrClosed) {
			return
		}
		kind := udpReadErrorKind(err)
		o.mu.Lock()
		o.state.ReceiveErrors++
		o.state.LastErrorKind = kind
		o.state.LastErrorAt = time.Now().UTC()
		o.mu.Unlock()
	}
}

// ReceiveFunc.PrettyName returns v4/v6 for the stock IP-specific routines.
// Other binds/platforms may return a Go function name. Accept only a bounded
// identifier, and never store or expose even that name.
func validUDPReaderName(value any) bool {
	name, ok := value.(string)
	if !ok || len(name) == 0 || len(name) > 128 {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// These categories describe the error only. In particular, neither timeout
// nor network implies a dead reader: the separate stopped callback supplies
// that observation, including WireGuard's consecutive-error exit condition.
func udpReadErrorKind(err error) string {
	var networkError net.Error
	if errors.As(err, &networkError) {
		if networkError.Timeout() {
			return "timeout"
		}
		if networkError.Temporary() {
			return "temporary"
		}
		return "network"
	}
	return "io"
}
