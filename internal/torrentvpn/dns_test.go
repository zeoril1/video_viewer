package torrentvpn

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const dnsTestNormal = 0
const dnsTestDrop = 1
const dnsTestTruncated = 2
const dnsTestMalformedThenValid = 3
const dnsTestNXDOMAIN = 4
const dnsTestServerFailure = 5

type resolverTestPair struct {
	manager                               *Manager
	wire                                  *wireTunnel
	udpMode                               atomic.Int32
	tcpDrop                               atomic.Bool
	dropAAAA                              atomic.Bool
	badNXDOMAIN                           atomic.Bool
	udpDelay                              atomic.Int64
	udpADelay, udpAAAADelay               atomic.Int64
	badQueries, udpA, udpAAAA, tcpQueries atomic.Int32
}

// Both DNS servers and the TCP destination exist only in the remote encrypted
// peer's private netstack. There is no ordinary host route to any test address.
func newResolverTestPair(t *testing.T, badFirst, dualStack bool) *resolverTestPair {
	t.Helper()
	clientKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good := netip.MustParseAddr("10.78.0.2")
	bad := netip.MustParseAddr("10.78.0.3")
	v6 := netip.MustParseAddr("fd78::2")
	tun, serverNet, err := netstack.CreateNetTUN([]netip.Addr{good, bad, v6}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	peer := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(peer.Close)
	if err := peer.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=0\npublic_key=%s\nallowed_ip=10.78.0.1/32\nallowed_ip=fd78::1/128\n", hex.EncodeToString(serverKey.Bytes()), hex.EncodeToString(clientKey.PublicKey().Bytes()))); err != nil {
		t.Fatal("cannot configure synthetic peer")
	}
	if err := peer.Up(); err != nil {
		t.Fatal("cannot start synthetic peer")
	}
	state, err := peer.IpcGet()
	if err != nil {
		t.Fatal("cannot inspect synthetic listener")
	}
	port := 0
	for _, line := range strings.Split(state, "\n") {
		if value, ok := strings.CutPrefix(line, "listen_port="); ok {
			port, _ = strconv.Atoi(value)
		}
	}
	if port == 0 {
		t.Fatal("synthetic listener did not bind")
	}
	pair := &resolverTestPair{}
	answer := func(query dnsmessage.Message, tcp, badServer bool) []byte {
		mode := pair.udpMode.Load()
		if tcp {
			mode = dnsTestNormal
		}
		response := dnsmessage.Message{Header: dnsmessage.Header{ID: query.ID, Response: true, Authoritative: true, RecursionAvailable: true}, Questions: query.Questions}
		if badServer && pair.badNXDOMAIN.Load() || mode == dnsTestNXDOMAIN {
			response.RCode = dnsmessage.RCodeNameError
		} else if mode == dnsTestServerFailure {
			response.RCode = dnsmessage.RCodeServerFailure
		} else if mode == dnsTestTruncated {
			response.Truncated = true
		} else {
			for _, q := range query.Questions {
				switch q.Type {
				case dnsmessage.TypeA:
					response.Answers = append(response.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AResource{A: good.As4()}})
				case dnsmessage.TypeAAAA:
					response.Answers = append(response.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: q.Type, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AAAAResource{AAAA: v6.As16()}})
				}
			}
		}
		packet, _ := response.Pack()
		return packet
	}
	for _, ip := range []netip.Addr{bad, good} {
		socket, err := serverNet.ListenUDPAddrPort(netip.AddrPortFrom(ip, 53))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { socket.Close() })
		go func(ip netip.Addr) {
			buffer := make([]byte, 4096)
			for {
				n, source, err := socket.ReadFrom(buffer)
				if err != nil {
					return
				}
				var query dnsmessage.Message
				if query.Unpack(buffer[:n]) != nil {
					continue
				}
				isAAAA := len(query.Questions) > 0 && query.Questions[0].Type == dnsmessage.TypeAAAA
				if ip == bad {
					pair.badQueries.Add(1)
					if !pair.badNXDOMAIN.Load() {
						continue
					}
				} else {
					if isAAAA {
						pair.udpAAAA.Add(1)
					} else {
						pair.udpA.Add(1)
					}
				}
				if ip == good && (pair.udpMode.Load() == dnsTestDrop || isAAAA && pair.dropAAAA.Load()) {
					continue
				}
				packet := answer(query, false, ip == bad)
				if pair.udpMode.Load() == dnsTestMalformedThenValid && ip == good {
					_, _ = socket.WriteTo([]byte("malformed"), source)
					wrong := append([]byte(nil), packet...)
					binary.BigEndian.PutUint16(wrong[:2], query.ID+1)
					_, _ = socket.WriteTo(wrong, source)
				}
				delay := time.Duration(pair.udpDelay.Load())
				if isAAAA {
					delay += time.Duration(pair.udpAAAADelay.Load())
				} else {
					delay += time.Duration(pair.udpADelay.Load())
				}
				if delay > 0 {
					go func(packet []byte, source net.Addr) { time.Sleep(delay); _, _ = socket.WriteTo(packet, source) }(packet, source)
				} else {
					_, _ = socket.WriteTo(packet, source)
				}
			}
		}(ip)
	}
	tcpDNS, err := serverNet.ListenTCPAddrPort(netip.AddrPortFrom(good, 53))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tcpDNS.Close() })
	go func() {
		for {
			c, err := tcpDNS.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(time.Second))
				var header [2]byte
				if _, err := io.ReadFull(c, header[:]); err != nil {
					return
				}
				packet := make([]byte, int(binary.BigEndian.Uint16(header[:])))
				if _, err := io.ReadFull(c, packet); err != nil {
					return
				}
				var query dnsmessage.Message
				if query.Unpack(packet) != nil {
					return
				}
				pair.tcpQueries.Add(1)
				isAAAA := len(query.Questions) > 0 && query.Questions[0].Type == dnsmessage.TypeAAAA
				if pair.tcpDrop.Load() || isAAAA && pair.dropAAAA.Load() {
					_, _ = io.Copy(io.Discard, c)
					return
				}
				packet = answer(query, true, false)
				binary.BigEndian.PutUint16(header[:], uint16(len(packet)))
				_, _ = c.Write(append(header[:], packet...))
			}()
		}
	}()
	for _, ip := range []netip.Addr{good, v6} {
		target, err := serverNet.ListenTCPAddrPort(netip.AddrPortFrom(ip, 443))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { target.Close() })
		go func() {
			for {
				c, err := target.Accept()
				if err != nil {
					return
				}
				go func() { defer c.Close(); _ = c.SetDeadline(time.Now().Add(time.Second)); _, _ = io.Copy(io.Discard, c) }()
			}
		}()
	}
	dns := good.String()
	if badFirst {
		dns = bad.String() + "," + good.String()
	}
	addresses := "10.78.0.1/32"
	if dualStack {
		addresses += ",fd78::1/128"
	}
	config := fmt.Sprintf("[Interface]\nPrivateKey=%s\nAddress=%s\nDNS=%s\n[Peer]\nPublicKey=%s\nEndpoint=127.0.0.1:%d\nAllowedIPs=0.0.0.0/0,::/0\n", base64.StdEncoding.EncodeToString(clientKey.Bytes()), addresses, dns, base64.StdEncoding.EncodeToString(serverKey.PublicKey().Bytes()), port)
	pair.manager = NewManager(filepath.Join(t.TempDir(), "wg.conf"))
	t.Cleanup(pair.manager.Close)
	if _, err := pair.manager.Replace("synthetic.conf", []byte(config)); err != nil {
		t.Fatal(err)
	}
	network, _ := pair.manager.active()
	pair.wire = network.(*wireTunnel)
	pair.wire.dnsHedgeDelay = 25 * time.Millisecond
	return pair
}

func lookupResolverTest(t *testing.T, pair *resolverTestPair) ([]string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	return pair.wire.LookupContextHost(ctx, diagnosticHost)
}

func TestTunnelDNSRacesSilentFirstServerAndNormalDialUsesSameResolver(t *testing.T) {
	pair := newResolverTestPair(t, true, false)
	started := time.Now()
	addresses, err := lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 1 || time.Since(started) > 500*time.Millisecond || pair.udpA.Load() == 0 || pair.udpAAAA.Load() != 0 {
		t.Fatalf("healthy second DNS did not win: addresses=%v err=%v", addresses, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	c, err := pair.wire.DialContext(ctx, "tcp", diagnosticHost+":443")
	if err != nil {
		t.Fatal("normal poster TCP path still used serial DNS", err)
	}
	c.Close()
	stats := pair.wire.WireGuardDiagnostics()
	if !stats.Available || stats.LastHandshakeAt == nil || stats.RXBytes == 0 || stats.TXBytes == 0 {
		t.Fatal("test bypassed the real encrypted WireGuard peer")
	}
	pair.badNXDOMAIN.Store(true)
	addresses, err = lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 1 {
		t.Fatal("a fast NXDOMAIN from one DNS suppressed a valid answer from another", err)
	}
}

func TestTunnelDNSFallsBackToTCPAndKeepsSlowUDP(t *testing.T) {
	for _, mode := range []int32{dnsTestDrop, dnsTestTruncated, dnsTestServerFailure, dnsTestMalformedThenValid} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			pair := newResolverTestPair(t, false, false)
			pair.udpMode.Store(mode)
			addresses, err := lookupResolverTest(t, pair)
			if err != nil || len(addresses) != 1 {
				t.Fatalf("DNS mode=%d addresses=%v err=%v", mode, addresses, err)
			}
			if mode != dnsTestMalformedThenValid && pair.tcpQueries.Load() == 0 {
				t.Fatal("no actual in-tunnel TCP DNS query was sent")
			}
		})
	}
	pair := newResolverTestPair(t, false, false)
	pair.udpDelay.Store(int64(90 * time.Millisecond))
	pair.tcpDrop.Store(true)
	addresses, err := lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 1 || pair.tcpQueries.Load() == 0 {
		t.Fatal("TCP hedging discarded a later valid UDP response", err)
	}
}

func TestTunnelDNSDualStackAndUnresponsiveFamily(t *testing.T) {
	pair := newResolverTestPair(t, false, true)
	addresses, err := lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 2 || addresses[0] != "fd78::2" || addresses[1] != "10.78.0.2" {
		t.Fatalf("healthy address family was lost or reordered: %v %v", addresses, err)
	}
	pair.dropAAAA.Store(true)
	started := time.Now()
	addresses, err = lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 1 || addresses[0] != "10.78.0.2" || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("silent AAAA blocked working A: %v %v", addresses, err)
	}
}

func TestTunnelDNSHonorsTCPFamilyInsteadOfReturningFastWrongFamily(t *testing.T) {
	for _, network := range []string{"tcp4", "tcp6"} {
		t.Run(network, func(t *testing.T) {
			pair := newResolverTestPair(t, false, true)
			pair.tcpDrop.Store(true)
			if network == "tcp4" {
				pair.udpADelay.Store(int64(250 * time.Millisecond))
			} else {
				pair.udpAAAADelay.Store(int64(250 * time.Millisecond))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			c, err := pair.wire.DialContext(ctx, network, diagnosticHost+":443")
			if err != nil {
				t.Fatalf("slow requested family lost to a faster unrelated family: %v", err)
			}
			c.Close()
			if network == "tcp4" && (pair.udpA.Load() == 0 || pair.udpAAAA.Load() != 0) {
				t.Fatal("tcp4 queried the wrong family")
			}
			if network == "tcp6" && (pair.udpAAAA.Load() == 0 || pair.udpA.Load() != 0) {
				t.Fatal("tcp6 queried the wrong family")
			}
		})
	}
}

func TestTunnelDNSCancellationDuringFamilyGraceDoesNotReturnPartialSuccess(t *testing.T) {
	pair := newResolverTestPair(t, false, true)
	if _, err := lookupResolverTest(t, pair); err != nil {
		t.Fatal(err)
	}
	pair.dropAAAA.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	addresses, err := pair.wire.LookupContextHost(ctx, diagnosticHost)
	if !errors.Is(err, context.DeadlineExceeded) || len(addresses) != 0 {
		t.Fatalf("cancelled lookup returned partial success: %v %v", addresses, err)
	}
}

func TestTunnelDNSNXDOMAINAndCancellationCloseSockets(t *testing.T) {
	pair := newResolverTestPair(t, false, false)
	pair.udpMode.Store(dnsTestNXDOMAIN)
	_, err := lookupResolverTest(t, pair)
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Fatalf("NXDOMAIN classification: %v", err)
	}
	pair.udpMode.Store(dnsTestDrop)
	pair.tcpDrop.Store(true)
	for _, closeTunnel := range []bool{false, true} {
		before := pair.tcpQueries.Load()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := pair.wire.LookupContextHost(ctx, diagnosticHost); done <- err }()
		deadline := time.Now().Add(time.Second)
		for pair.tcpQueries.Load() == before && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if pair.tcpQueries.Load() == before {
			cancel()
			t.Fatal("TCP hedge never began")
		}
		if closeTunnel {
			pair.manager.Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("cancelled DNS unexpectedly succeeded")
			}
		case <-time.After(time.Second):
			t.Fatal("cancelled DNS leaked a blocked goroutine")
		}
		cancel()
		pair.wire.mu.Lock()
		remaining := len(pair.wire.connections)
		pair.wire.mu.Unlock()
		if remaining != 0 {
			t.Fatalf("DNS leaked %d tracked sockets", remaining)
		}
	}
}

func TestTunnelDNSTCPHedgeIsNotStarvedByUDPResourceLimit(t *testing.T) {
	pair := newResolverTestPair(t, false, false)
	for i := 0; i < cap(pair.wire.dnsUDPSlots); i++ {
		pair.wire.dnsUDPSlots <- struct{}{}
	}
	defer func() {
		for len(pair.wire.dnsUDPSlots) > 0 {
			<-pair.wire.dnsUDPSlots
		}
	}()
	addresses, err := lookupResolverTest(t, pair)
	if err != nil || len(addresses) != 1 || pair.tcpQueries.Load() == 0 || pair.udpA.Load() != 0 {
		t.Fatalf("saturated UDP slots suppressed the independently reserved TCP hedge: %v %v", addresses, err)
	}
}

func TestTunnelDNSAnswerValidationAndServerBounds(t *testing.T) {
	name, _ := dnsmessage.NewName("example.com.")
	question := dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	message := dnsmessage.Message{Header: dnsmessage.Header{ID: 42, Response: true}, Questions: []dnsmessage.Question{question}, Answers: []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}, Body: &dnsmessage.AResource{A: [4]byte{1, 2, 3, 4}}}}}
	packet, _ := message.Pack()
	if addresses, err := parseDNSAnswer(packet, 42, question, true); err != nil || len(addresses) != 1 {
		t.Fatal("valid DNS answer rejected")
	}
	for _, bad := range [][]byte{nil, []byte("invalid"), append([]byte{0, 43}, packet[2:]...)} {
		if _, err := parseDNSAnswer(bad, 42, question, true); !errors.Is(err, errDNSInvalid) {
			t.Fatal("mismatched DNS packet accepted")
		}
	}
	wrong := question
	wrong.Type = dnsmessage.TypeAAAA
	if _, err := parseDNSAnswer(packet, 42, wrong, true); !errors.Is(err, errDNSInvalid) {
		t.Fatal("wrong question type accepted")
	}
	resourceBomb := append([]byte(nil), packet...)
	binary.BigEndian.PutUint16(resourceBomb[6:8], 65535)
	if _, err := parseDNSAnswer(resourceBomb, 42, question, true); !errors.Is(err, errDNSInvalid) {
		t.Fatal("unbounded DNS resource counts accepted")
	}
	message.OpCode = 1
	badOpcode, _ := message.Pack()
	if _, err := parseDNSAnswer(badOpcode, 42, question, true); !errors.Is(err, errDNSInvalid) {
		t.Fatal("nonquery response opcode accepted")
	}
	message.OpCode = 0
	unrelated, _ := dnsmessage.NewName("unrelated.example.")
	message.Answers[0].Header.Name = unrelated
	unrelatedPacket, _ := message.Pack()
	if _, err := parseDNSAnswer(unrelatedPacket, 42, question, true); err == nil {
		t.Fatal("unrelated address answer was accepted")
	}
	alias, _ := dnsmessage.NewName("cdn.example.com.")
	message.Answers[0].Header.Name = alias
	message.Answers = append(message.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: name, Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET}, Body: &dnsmessage.CNAMEResource{CNAME: alias}})
	aliasPacket, _ := message.Pack()
	if addresses, err := parseDNSAnswer(aliasPacket, 42, question, true); err != nil || len(addresses) != 1 {
		t.Fatal("valid bounded CNAME chain rejected", err)
	}
	message.Answers = append(message.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: alias, Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET}, Body: &dnsmessage.CNAMEResource{CNAME: name}})
	cyclePacket, _ := message.Pack()
	if _, err := parseDNSAnswer(cyclePacket, 42, question, true); !errors.Is(err, errDNSInvalid) {
		t.Fatal("CNAME loop was accepted")
	}
	wire := &wireTunnel{hasV4: true}
	for i := 1; i <= 20; i++ {
		wire.dnsServers = append(wire.dnsServers, netip.AddrFrom4([4]byte{10, 0, 0, byte(i)}))
	}
	first := wire.selectedDNSServers()
	second := wire.selectedDNSServers()
	if len(first) != 8 || len(second) != 8 || first[0] == second[0] {
		t.Fatal("configured DNS fan-out is unbounded or does not rotate")
	}
}
