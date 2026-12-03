package torrentvpn

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const udpReaderStarted = "Routine: receive incoming %s - started"
const udpReaderStopped = "Routine: receive incoming %s - stopped"
const udpReaderError = "Failed to receive %s packet: %v"

type udpObserverTestError struct {
	timeout, temporary bool
}

func (e udpObserverTestError) Error() string   { panic("observer must not format raw errors") }
func (e udpObserverTestError) Timeout() bool   { return e.timeout }
func (e udpObserverTestError) Temporary() bool { return e.temporary }

func TestUDPObserverTracksActualReaderLifecycle(t *testing.T) {
	var observer wireUDPObserver
	logger := observer.logger()
	logger.Verbosef(udpReaderStarted, "v4")
	logger.Verbosef(udpReaderStarted, "v6")
	logger.Verbosef(udpReaderError, "v4", udpObserverTestError{})
	state := observer.snapshot()
	if state.StartedReaders != 2 || state.ActiveReaders != 2 || state.StoppedReaders != 0 || state.ReceiveErrors != 1 {
		t.Fatalf("an error must not imply a stopped reader: %+v", state)
	}
	logger.Verbosef(udpReaderStopped, "v4")
	if state := observer.snapshot(); state.ActiveIPv4Readers != 0 || state.ActiveIPv6Readers != 1 || state.LastStoppedFamily != "IPv4" {
		t.Fatalf("a surviving IPv6 reader hid a stopped IPv4 reader: %+v", state)
	}
	logger.Verbosef(udpReaderStopped, "v6")
	logger.Verbosef(udpReaderStarted, "receive") // Other stock/custom bind names are not exposed.
	state = observer.snapshot()
	if state.StartedReaders != 3 || state.ActiveReaders != 1 || state.StoppedReaders != 2 || state.LastStoppedAt.IsZero() {
		t.Fatalf("wrong restart/lifecycle counters: %+v", state)
	}
	if state.ActiveIPv4Readers != 0 || state.ActiveIPv6Readers != 0 || state.LastStoppedFamily != "IPv6" {
		t.Fatalf("wrong known-family counters: %+v", state)
	}
	logger.Verbosef(udpReaderStopped, "receive")
	if state := observer.snapshot(); state.LastStoppedFamily != "" {
		t.Fatal("unknown reader name must not become a family label")
	}
}

func TestUDPObserverClassifiesWithoutFormattingOrRetainingErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"timeout", udpObserverTestError{timeout: true}, "timeout"},
		{"temporary", udpObserverTestError{temporary: true}, "temporary"},
		{"network", udpObserverTestError{}, "network"},
		{"wrapped timeout", &net.OpError{Op: "private-key-secret", Net: "udp", Addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 50), Port: 51820}, Err: udpObserverTestError{timeout: true}}, "timeout"},
		{"io", errors.New("private-key-secret endpoint=192.0.2.50:51820 payload-secret"), "io"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var observer wireUDPObserver
			before := time.Now().UTC()
			observer.logger().Verbosef(udpReaderError, "v4", test.err)
			state := observer.snapshot()
			if state.ReceiveErrors != 1 || state.LastErrorKind != test.want || state.LastErrorAt.Before(before) || state.LastErrorAt.After(time.Now().UTC()) {
				t.Fatalf("wrong safe error metadata: %+v", state)
			}
			encoded, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			for _, forbidden := range []string{"private-key-secret", "192.0.2.50", "51820", "payload-secret"} {
				if strings.Contains(string(encoded), forbidden) {
					t.Fatal("raw error metadata escaped into snapshot")
				}
			}
		})
	}
}

func TestUDPObserverIgnoresClosedUnknownAndMalformedLogs(t *testing.T) {
	var observer wireUDPObserver
	logger := observer.logger()
	logger.Verbosef(udpReaderError, "v4", net.ErrClosed)
	logger.Verbosef(udpReaderError, "v4", fmt.Errorf("secret: %w", net.ErrClosed))
	logger.Verbosef(udpReaderError, "v4", nil)
	logger.Verbosef(udpReaderError, "v4", "not an error")
	logger.Verbosef(udpReaderError, "v4")
	logger.Verbosef(udpReaderError, 4, errors.New("ignored"))
	logger.Verbosef(udpReaderStarted)
	logger.Verbosef(udpReaderStarted, "")
	logger.Verbosef(udpReaderStarted, "private@endpoint")
	logger.Verbosef(udpReaderStarted, strings.Repeat("x", 129))
	logger.Verbosef("Routine: receive incoming %s - started\n", "v4")
	logger.Verbosef("unrelated %v", udpObserverTestError{})
	logger.Errorf(udpReaderError, "v4", udpObserverTestError{})
	if state := observer.snapshot(); state != (udpReaderSnapshot{}) {
		t.Fatalf("unrelated or closed messages changed diagnostics: %+v", state)
	}
	// An unmatched stop is recorded but never underflows the active count.
	logger.Verbosef(udpReaderStopped, "v4")
	if state := observer.snapshot(); state.ActiveReaders != 0 || state.StoppedReaders != 1 {
		t.Fatalf("active-reader count underflow: %+v", state)
	}
	var absent *wireUDPObserver
	absent.logger().Verbosef(udpReaderStarted, "v4")
	if absent.snapshot() != (udpReaderSnapshot{}) {
		t.Fatal("nil observer must stay empty")
	}
}

func TestUDPObserverConcurrentLifecycleAndSnapshots(t *testing.T) {
	var observer wireUDPObserver
	logger := observer.logger()
	const workers, iterations = 12, 100
	var workersDone sync.WaitGroup
	for range workers {
		workersDone.Go(func() {
			for range iterations {
				logger.Verbosef(udpReaderStarted, "v4")
				logger.Verbosef(udpReaderError, "v4", udpObserverTestError{temporary: true})
				_ = observer.snapshot()
				logger.Verbosef(udpReaderStopped, "v4")
			}
		})
	}
	workersDone.Wait()
	state := observer.snapshot()
	if state.ActiveReaders != 0 || state.StartedReaders != workers*iterations || state.StoppedReaders != workers*iterations || state.ReceiveErrors != workers*iterations {
		t.Fatalf("concurrent events lost: %+v", state)
	}
}

// This bind has no socket or network access. The real stock WireGuard receive
// loop emits the messages, so an upstream format or error-exit change is caught.
type udpObserverTerminalBind struct{ conn.Bind }

func (*udpObserverTerminalBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	return []conn.ReceiveFunc{udpObserverReceiveIPv4}, 0, nil
}
func (*udpObserverTerminalBind) Close() error         { return nil }
func (*udpObserverTerminalBind) SetMark(uint32) error { return nil }
func (*udpObserverTerminalBind) BatchSize() int       { return 1 }
func udpObserverReceiveIPv4([][]byte, []int, []conn.Endpoint) (int, error) {
	return 0, udpObserverTestError{}
}

func TestUDPObserverMatchesPinnedWireGuardReceiveLoop(t *testing.T) {
	tun, _, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("192.0.2.2")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	var observer wireUDPObserver
	dev := device.NewDevice(tun, &udpObserverTerminalBind{}, observer.logger())
	defer dev.Close()
	if err := dev.Up(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		state := observer.snapshot()
		if state.StoppedReaders != 0 {
			if state.ActiveReaders != 0 || state.StartedReaders != 1 || state.StoppedReaders != 1 || state.ReceiveErrors != 1 || state.LastErrorKind != "network" {
				t.Fatalf("stock receive-loop observations differ: %+v", state)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("stock WireGuard reader stop was not observed")
}
