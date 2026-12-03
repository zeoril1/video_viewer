package torrentvpn

import (
	"strings"
	"testing"
)

func TestNamespaceUDPUsesNamedFieldsAndOmitsUnavailableCounters(t *testing.T) {
	v4 := parseNamespaceUDP(strings.NewReader("Tcp: Other\nTcp: 99\nUdp: OutDatagrams RcvbufErrors InDatagrams InErrors\nUdp: 301 2 173 6\n"), false)
	v6 := parseNamespaceUDP(strings.NewReader("Ip6InReceives 1000\nUdp6InErrors 6\nUdp6InDatagrams 173\nUdp6RcvbufErrors 2\n"), true)
	want := namespaceUDPStats{Received: 173, InputErrors: 6, BufferErrors: 2}
	if v4 == nil || v6 == nil || *v4 != want || *v6 != want {
		t.Fatalf("wrong namespace counters: v4=%v v6=%v", v4, v6)
	}
	if parseNamespaceUDP(strings.NewReader("Udp: InDatagrams InErrors RcvbufErrors\nUdp: 173 6 bad\n"), false) != nil ||
		parseNamespaceUDP(strings.NewReader("Udp6InDatagrams 173\nUdp6RcvbufErrors 2\n"), true) != nil {
		t.Fatal("unreadable counters presented as measured zeros")
	}
	if namespaceUDPChange(v4, &namespaceUDPStats{}) != nil {
		t.Fatal("a counter reset was treated as UDP activity")
	}
}
