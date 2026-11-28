package vless

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"

	"github.com/xtls/xray-core/app/dispatcher"
	xlog "github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/proxyman"
	_ "github.com/xtls/xray-core/app/proxyman/outbound"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless"
	vout "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/reality"
	_ "github.com/xtls/xray-core/transport/internet/tagged/taggedimpl"
	_ "github.com/xtls/xray-core/transport/internet/tcp"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
	"github.com/xtls/xray-core/transport/internet/websocket"
)

type engine interface {
	Dial(context.Context, xnet.Destination) (net.Conn, error)
	Close() error
}

type xrayEngine struct{ instance *core.Instance }

func (e *xrayEngine) Dial(ctx context.Context, destination xnet.Destination) (net.Conn, error) {
	return core.Dial(ctx, e.instance, destination)
}
func (e *xrayEngine) Close() error { return e.instance.Close() }

// Xray's initialization touches its own process-wide default dialer/logger.
// Serialize setup; endpoints are pinned IPs, with no custom global dialers,
// dialerProxy, DNS app, freedom outbound, inbound or host-route configuration.
var engineBuildMu sync.Mutex

func engineConfig(p Profile, ip netip.Addr) *core.Config {
	stream := &internet.StreamConfig{ProtocolName: "tcp"}
	if p.transport == "ws" {
		stream.ProtocolName = "websocket"
		stream.TransportSettings = []*internet.TransportConfig{{ProtocolName: "websocket", Settings: serial.ToTypedMessage(&websocket.Config{Host: p.wsHost, Path: p.path, Ed: p.earlyData})}}
	}
	if p.security == "tls" {
		config := &xtls.Config{ServerName: p.serverName, Fingerprint: p.fingerprint, NextProtocol: append([]string(nil), p.alpn...), MinVersion: "1.2"}
		if len(p.rootCA) > 0 {
			config.Certificate = []*xtls.Certificate{{Certificate: p.rootCA, Usage: xtls.Certificate_AUTHORITY_VERIFY}}
		}
		stream.SecurityType = serial.GetMessageType(config)
		stream.SecuritySettings = []*serial.TypedMessage{serial.ToTypedMessage(config)}
	} else {
		config := &reality.Config{ServerName: p.serverName, Fingerprint: p.fingerprint, PublicKey: append([]byte(nil), p.publicKey...), ShortId: append([]byte(nil), p.shortID...), SpiderX: p.spiderX, SpiderY: make([]int64, 10)}
		stream.SecurityType = serial.GetMessageType(config)
		stream.SecuritySettings = []*serial.TypedMessage{serial.ToTypedMessage(config)}
	}
	account := &vless.Account{Id: p.id, Flow: p.flow, Encryption: "none"}
	return &core.Config{
		App:      []*serial.TypedMessage{serial.ToTypedMessage(&xlog.Config{ErrorLogType: xlog.LogType_None, AccessLogType: xlog.LogType_None}), serial.ToTypedMessage(&dispatcher.Config{}), serial.ToTypedMessage(&proxyman.OutboundConfig{})},
		Outbound: []*core.OutboundHandlerConfig{{Tag: "vless", SenderSettings: serial.ToTypedMessage(&proxyman.SenderConfig{StreamSettings: stream}), ProxySettings: serial.ToTypedMessage(&vout.Config{Vnext: &protocol.ServerEndpoint{Address: xnet.NewIPOrDomain(xnet.IPAddress(ip.AsSlice())), Port: uint32(p.port), User: &protocol.User{Account: serial.ToTypedMessage(account)}}})}},
	}
}

func openEngine(ctx context.Context, p Profile, ip netip.Addr) (engine, error) {
	engineBuildMu.Lock()
	defer engineBuildMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	instance, err := core.New(engineConfig(p, ip))
	if err != nil {
		return nil, errors.New("Не удалось создать VLESS-соединение")
	}
	if err := instance.Start(); err != nil {
		_ = instance.Close()
		return nil, errors.New("Не удалось запустить VLESS-соединение")
	}
	if err := ctx.Err(); err != nil {
		_ = instance.Close()
		return nil, err
	}
	return &xrayEngine{instance: instance}, nil
}
