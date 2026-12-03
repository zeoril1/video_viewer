package proxycheck

import (
	"context"
	"net"
	"strings"
)

type vlessNetwork interface {
	DialContext(context.Context, string, string, string) (net.Conn, error)
	Close()
}

func isVLESS(raw string) bool { return strings.HasPrefix(strings.ToLower(raw), "vless://") }
