package proxycheck

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strconv"
)

// openSOCKSTunnel never resolves a hostname. Classic SOCKS4 resolution, when
// explicitly requested, is performed by the caller before opening the proxy.
func openSOCKSTunnel(ctx context.Context, connection net.Conn, proxy *url.URL, destination string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	host, portText, err := net.SplitHostPort(destination)
	if err != nil {
		return errProxyProtocol
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return errProxyProtocol
	}
	ip, ipErr := netip.ParseAddr(host)
	if ipErr == nil {
		ip = ip.Unmap()
	}
	switch proxy.Scheme {
	case "socks4", "socks4a":
		request := []byte{4, 1, byte(port >> 8), byte(port)}
		remoteName := false
		if ipErr == nil {
			if !ip.Is4() {
				return errProxyProtocol
			}
			bytes := ip.As4()
			request = append(request, bytes[:]...)
		} else {
			if proxy.Scheme != "socks4a" || len(host) == 0 || len(host) > 253 {
				return errProxyProtocol
			}
			request = append(request, 0, 0, 0, 1)
			remoteName = true
		}
		if proxy.User != nil {
			request = append(request, []byte(proxy.User.Username())...)
		}
		request = append(request, 0)
		if remoteName {
			request = append(request, []byte(host)...)
			request = append(request, 0)
		}
		if err := socksWrite(connection, request); err != nil {
			return err
		}
		var response [8]byte
		if _, err := io.ReadFull(connection, response[:]); err != nil {
			return errProxyProtocol
		}
		if response[0] != 0 || response[1] != 90 {
			return errProxyProtocol
		}
		return nil
	case "socks5", "socks5h":
		method := byte(0)
		if proxy.User != nil {
			method = 2
		}
		if err := socksWrite(connection, []byte{5, 1, method}); err != nil {
			return err
		}
		var response [2]byte
		if _, err := io.ReadFull(connection, response[:]); err != nil || response[0] != 5 || response[1] != method {
			return errProxyProtocol
		}
		if method == 2 {
			username := proxy.User.Username()
			password, _ := proxy.User.Password()
			if len(username) == 0 || len(username) > 255 || len(password) == 0 || len(password) > 255 {
				return errProxyProtocol
			}
			auth := []byte{1, byte(len(username))}
			auth = append(auth, username...)
			auth = append(auth, byte(len(password)))
			auth = append(auth, password...)
			if err := socksWrite(connection, auth); err != nil {
				return err
			}
			if _, err := io.ReadFull(connection, response[:]); err != nil || response[0] != 1 || response[1] != 0 {
				return errProxyProtocol
			}
		}
		request := []byte{5, 1, 0}
		switch {
		case ipErr == nil && ip.Is4():
			address := ip.As4()
			request = append(request, 1)
			request = append(request, address[:]...)
		case ipErr == nil && ip.Is6():
			address := ip.As16()
			request = append(request, 4)
			request = append(request, address[:]...)
		default:
			if len(host) == 0 || len(host) > 253 {
				return errProxyProtocol
			}
			request = append(request, 3, byte(len(host)))
			request = append(request, host...)
		}
		request = binary.BigEndian.AppendUint16(request, uint16(port))
		if err := socksWrite(connection, request); err != nil {
			return err
		}
		var header [4]byte
		if _, err := io.ReadFull(connection, header[:]); err != nil || header[0] != 5 || header[1] != 0 || header[2] != 0 {
			return errProxyProtocol
		}
		length := 0
		switch header[3] {
		case 1:
			length = 4
		case 4:
			length = 16
		case 3:
			var size [1]byte
			if _, err := io.ReadFull(connection, size[:]); err != nil || size[0] == 0 {
				return errProxyProtocol
			}
			length = int(size[0])
		default:
			return errProxyProtocol
		}
		var address [257]byte
		if _, err := io.ReadFull(connection, address[:length+2]); err != nil {
			return errProxyProtocol
		}
		return nil
	default:
		return errProxyProtocol
	}
}
func socksWrite(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := writer.Write(data)
		if n < 0 || n > len(data) || n == 0 || err != nil {
			return errProxyProtocol
		}
		data = data[n:]
	}
	return nil
}
