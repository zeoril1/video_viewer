package torrentvpn

import (
	"bufio"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// These Linux counters cover the network namespace, not a single UDP socket.
type namespaceUDPStats struct {
	Received     uint64 `json:"received"`
	InputErrors  uint64 `json:"input_errors"`
	BufferErrors uint64 `json:"receive_buffer_errors"`
}

func readNamespaceUDP(ipv6 bool) *namespaceUDPStats {
	if runtime.GOOS != "linux" {
		return nil
	}
	path := "/proc/self/net/snmp"
	if ipv6 {
		path = "/proc/self/net/snmp6"
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	return parseNamespaceUDP(f, ipv6)
}

func parseNamespaceUDP(r io.Reader, ipv6 bool) *namespaceUDPStats {
	var stats namespaceUDPStats
	var found int
	set := func(name, value string) {
		number, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return
		}
		switch name {
		case "InDatagrams":
			stats.Received = number
			found |= 1
		case "InErrors":
			stats.InputErrors = number
			found |= 2
		case "RcvbufErrors":
			stats.BufferErrors = number
			found |= 4
		}
	}
	scanner := bufio.NewScanner(io.LimitReader(r, 64<<10))
	var header []string
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if ipv6 {
			if len(fields) == 2 {
				if name, ok := strings.CutPrefix(fields[0], "Udp6"); ok {
					set(name, fields[1])
				}
			}
			continue
		}
		if len(fields) == 0 || fields[0] != "Udp:" {
			continue
		}
		if header == nil {
			header = fields
			continue
		}
		if len(fields) != len(header) {
			return nil
		}
		for i, name := range header[1:] {
			set(name, fields[i+1])
		}
		break
	}
	if scanner.Err() != nil || found != 7 {
		return nil
	}
	return &stats
}

func namespaceUDPChange(before, after *namespaceUDPStats) *namespaceUDPStats {
	if before == nil || after == nil || after.Received < before.Received ||
		after.InputErrors < before.InputErrors || after.BufferErrors < before.BufferErrors {
		return nil
	}
	return &namespaceUDPStats{
		Received:     after.Received - before.Received,
		InputErrors:  after.InputErrors - before.InputErrors,
		BufferErrors: after.BufferErrors - before.BufferErrors,
	}
}
