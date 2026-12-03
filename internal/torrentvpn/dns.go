package torrentvpn

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const dnsServerLimit = 8
const dnsTCPHedgeDelay = 800 * time.Millisecond
const dnsFamilyGrace = 150 * time.Millisecond

var errDNSInvalid = errors.New("invalid DNS response")
var errDNSTruncated = errors.New("truncated DNS response")
var errDNSNotFound = errors.New("DNS returned no matching addresses")

type vpnDNSResult struct {
	kind      dnsmessage.Type
	addresses []string
	err       error
}

// Destination DNS never consults /etc/hosts, system resolvers or direct sockets.
// Race configured servers; a silent first server cannot consume the whole
// CONNECT deadline before a healthy second server gets its first query.
func (w *wireTunnel) LookupContextHost(ctx context.Context, host string) ([]string, error) {
	return w.lookupContextHost(ctx, host, w.hasV4, w.hasV6)
}

func (w *wireTunnel) lookupContextHost(ctx context.Context, host string, wantV4, wantV6 bool) ([]string, error) {
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return nil, net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, stopTimeout := context.WithTimeout(ctx, 5*time.Second)
	defer stopTimeout()
	if ip, err := netip.ParseAddr(host); err == nil {
		return []string{ip.String()}, nil
	}
	if !validHost(host) {
		return nil, &net.DNSError{Err: "invalid DNS name", Name: host, IsNotFound: true}
	}
	name, err := dnsmessage.NewName(strings.TrimSuffix(host, ".") + ".")
	if err != nil {
		return nil, &net.DNSError{Err: "invalid DNS name", Name: host, IsNotFound: true}
	}
	servers := w.selectedDNSServers()
	if len(servers) == 0 {
		return nil, &net.DNSError{Err: "no reachable DNS address family configured", Name: host}
	}
	var types []dnsmessage.Type
	if wantV4 && w.hasV4 {
		types = append(types, dnsmessage.TypeA)
	}
	if wantV6 && w.hasV6 {
		types = append(types, dnsmessage.TypeAAAA)
	}
	if len(types) == 0 {
		return nil, &net.DNSError{Err: "no VPN address family configured", Name: host}
	}
	ctx, cancel := context.WithCancel(ctx)
	results := make(chan vpnDNSResult, len(servers)*len(types))
	var workers sync.WaitGroup
	for _, server := range servers {
		for _, kind := range types {
			workers.Add(1)
			go func(server netip.Addr, kind dnsmessage.Type) {
				defer workers.Done()
				addresses, err := w.resolveAtServer(ctx, server, dnsmessage.Question{Name: name, Type: kind, Class: dnsmessage.ClassINET})
				results <- vpnDNSResult{kind: kind, addresses: addresses, err: err}
			}(server, kind)
		}
	}
	defer func() { cancel(); workers.Wait() }()
	var timer *time.Timer
	var grace <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	answers := map[dnsmessage.Type][]string{}
	collected := func() []string {
		return append(append([]string{}, answers[dnsmessage.TypeAAAA]...), answers[dnsmessage.TypeA]...)
	}
	var firstErr error
	for remaining := len(servers) * len(types); remaining > 0; {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-grace:
			return collected(), nil
		case result := <-results:
			remaining--
			if result.err != nil {
				if firstErr == nil {
					firstErr = result.err
				}
				continue
			}
			if len(result.addresses) > 0 && len(answers[result.kind]) == 0 {
				answers[result.kind] = result.addresses
				if len(types) == 1 || len(answers) == len(types) {
					return collected(), nil
				}
				if timer == nil {
					timer = time.NewTimer(dnsFamilyGrace)
					grace = timer.C
				}
			}
		}
	}
	if len(answers) > 0 {
		return collected(), nil
	}
	if firstErr == nil {
		firstErr = errDNSNotFound
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var timeout net.Error
	isTimeout := errors.Is(firstErr, context.DeadlineExceeded) || errors.As(firstErr, &timeout) && timeout.Timeout()
	return nil, &net.DNSError{Err: "VPN DNS lookup failed", Name: host, IsNotFound: errors.Is(firstErr, errDNSNotFound), IsTimeout: isTimeout, IsTemporary: isTimeout}
}

func (w *wireTunnel) selectedDNSServers() []netip.Addr {
	var usable []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, server := range w.dnsServers {
		server = server.Unmap()
		if seen[server] || server.Is4() && !w.hasV4 || server.Is6() && !w.hasV6 {
			continue
		}
		seen[server] = true
		usable = append(usable, server)
	}
	if len(usable) <= dnsServerLimit {
		return usable
	}
	start := int((w.dnsCursor.Add(dnsServerLimit) - dnsServerLimit) % uint64(len(usable)))
	selected := make([]netip.Addr, 0, dnsServerLimit)
	for i := 0; i < dnsServerLimit; i++ {
		selected = append(selected, usable[(start+i)%len(usable)])
	}
	return selected
}

// Start TCP after a short UDP head start, but keep UDP eligible until the shared
// deadline. A slow valid UDP reply still works when the DNS server blocks TCP.
func (w *wireTunnel) resolveAtServer(ctx context.Context, server netip.Addr, question dnsmessage.Question) ([]string, error) {
	var random [2]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	id := binary.BigEndian.Uint16(random[:])
	query := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{question}}
	packet, err := query.Pack()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var attempts sync.WaitGroup
	results := make(chan vpnDNSResult, 2)
	launch := func(tcp bool) {
		attempts.Add(1)
		go func() {
			defer attempts.Done()
			addresses, err := w.exchangeDNS(ctx, server, question, id, packet, tcp)
			results <- vpnDNSResult{addresses: addresses, err: err}
		}()
	}
	defer func() { cancel(); attempts.Wait() }()
	launch(false)
	delay := w.dnsHedgeDelay
	if delay <= 0 {
		delay = dnsTCPHedgeDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	tcpStarted := false
	finished := 0
	var firstErr error
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			if !tcpStarted {
				tcpStarted = true
				launch(true)
			}
		case result := <-results:
			finished++
			if result.err == nil && len(result.addresses) > 0 {
				return result.addresses, nil
			}
			if firstErr == nil {
				firstErr = result.err
			}
			if !tcpStarted {
				if errors.Is(result.err, errDNSNotFound) {
					return nil, result.err
				}
				tcpStarted = true
				launch(true)
			}
			if finished == 2 {
				return nil, firstErr
			}
		}
	}
}

func (w *wireTunnel) exchangeDNS(ctx context.Context, server netip.Addr, question dnsmessage.Question, id uint16, packet []byte, tcp bool) ([]string, error) {
	slots := w.dnsUDPSlots
	if tcp {
		slots = w.dnsTCPSlots
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var raw net.Conn
	var err error
	address := netip.AddrPortFrom(server, 53)
	if tcp {
		raw, err = w.net.DialContextTCPAddrPort(ctx, address)
	} else {
		raw, err = w.net.DialUDPAddrPort(netip.AddrPort{}, address)
	}
	if err != nil {
		return nil, err
	}
	c, err := w.trackConnection(raw)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	defer func() { stop(); _ = c.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		if err := c.SetDeadline(deadline); err != nil {
			return nil, err
		}
	}
	if tcp {
		framed := make([]byte, len(packet)+2)
		binary.BigEndian.PutUint16(framed[:2], uint16(len(packet)))
		copy(framed[2:], packet)
		if err := writeDNSStream(c, framed); err != nil {
			return nil, err
		}
		var length [2]byte
		if _, err := io.ReadFull(c, length[:]); err != nil {
			return nil, err
		}
		n := int(binary.BigEndian.Uint16(length[:]))
		if n < 12 {
			return nil, errDNSInvalid
		}
		answer := make([]byte, n)
		if _, err := io.ReadFull(c, answer); err != nil {
			return nil, err
		}
		return parseDNSAnswer(answer, id, question, false)
	}
	if n, err := c.Write(packet); err != nil {
		return nil, err
	} else if n != len(packet) {
		return nil, io.ErrShortWrite
	}
	buffer := make([]byte, 4096)
	for {
		n, err := c.Read(buffer)
		if err != nil {
			return nil, err
		}
		addresses, err := parseDNSAnswer(buffer[:n], id, question, true)
		if errors.Is(err, errDNSInvalid) {
			continue
		} // Ignore mismatched/unsolicited packets.
		return addresses, err
	}
}

func writeDNSStream(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func parseDNSAnswer(packet []byte, id uint16, question dnsmessage.Question, udp bool) ([]string, error) {
	var parser dnsmessage.Parser
	header, err := parser.Start(packet)
	if err != nil || !header.Response || header.ID != id || header.OpCode != 0 {
		return nil, errDNSInvalid
	}
	q, err := parser.Question()
	if err != nil || q.Type != question.Type || q.Class != question.Class || !strings.EqualFold(q.Name.String(), question.Name.String()) {
		return nil, errDNSInvalid
	}
	if _, err := parser.Question(); err != dnsmessage.ErrSectionDone {
		return nil, errDNSInvalid
	}
	if header.Truncated {
		if udp {
			return nil, errDNSTruncated
		}
		return nil, errDNSInvalid
	}
	// Bound decoder allocations before Unpack trusts DNS resource counts.
	if len(packet) < 12 || int(binary.BigEndian.Uint16(packet[6:8]))+int(binary.BigEndian.Uint16(packet[8:10]))+int(binary.BigEndian.Uint16(packet[10:12])) > 256 {
		return nil, errDNSInvalid
	}
	var message dnsmessage.Message
	if message.Unpack(packet) != nil {
		return nil, errDNSInvalid
	}
	if header.RCode == dnsmessage.RCodeNameError {
		return nil, errDNSNotFound
	}
	if header.RCode != dnsmessage.RCodeSuccess {
		return nil, errors.New("VPN DNS server refused or failed the query")
	}
	owners, err := dnsAnswerOwners(message.Answers, question.Name)
	if err != nil {
		return nil, err
	}
	var addresses []string
	seen := map[string]bool{}
	for _, answer := range message.Answers {
		if answer.Header.Class != dnsmessage.ClassINET || answer.Header.Type != question.Type || !owners[strings.ToLower(answer.Header.Name.String())] {
			continue
		}
		var ip netip.Addr
		switch body := answer.Body.(type) {
		case *dnsmessage.AResource:
			ip = netip.AddrFrom4(body.A)
		case *dnsmessage.AAAAResource:
			ip = netip.AddrFrom16(body.AAAA)
		default:
			continue
		}
		text := ip.String()
		if !seen[text] {
			addresses = append(addresses, text)
			seen[text] = true
		}
		if len(addresses) >= 32 {
			break
		}
	}
	if len(addresses) == 0 {
		return nil, errDNSNotFound
	}
	return addresses, nil
}

func dnsAnswerOwners(answers []dnsmessage.Resource, name dnsmessage.Name) (map[string]bool, error) {
	aliases := map[string]string{}
	for _, answer := range answers {
		if answer.Header.Class != dnsmessage.ClassINET || answer.Header.Type != dnsmessage.TypeCNAME {
			continue
		}
		body, ok := answer.Body.(*dnsmessage.CNAMEResource)
		if !ok {
			return nil, errDNSInvalid
		}
		owner, target := strings.ToLower(answer.Header.Name.String()), strings.ToLower(body.CNAME.String())
		if previous, exists := aliases[owner]; exists && previous != target {
			return nil, errDNSInvalid
		}
		aliases[owner] = target
	}
	owner := strings.ToLower(name.String())
	allowed := map[string]bool{owner: true}
	for depth := 0; depth < 8; depth++ {
		target, exists := aliases[owner]
		if !exists {
			return allowed, nil
		}
		if allowed[target] {
			return nil, errDNSInvalid
		}
		allowed[target] = true
		owner = target
	}
	if _, continues := aliases[owner]; continues {
		return nil, errDNSInvalid
	}
	return allowed, nil
}
