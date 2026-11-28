package vless

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	realitylib "github.com/xtls/reality"

	"github.com/xtls/xray-core/app/dispatcher"
	xlog "github.com/xtls/xray-core/app/log"
	"github.com/xtls/xray-core/app/proxyman"
	_ "github.com/xtls/xray-core/app/proxyman/inbound"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/freedom"
	xvless "github.com/xtls/xray-core/proxy/vless"
	vin "github.com/xtls/xray-core/proxy/vless/inbound"
	"github.com/xtls/xray-core/transport/internet/reality"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

func startProtocolServer(t *testing.T, profile Profile, origin *httptest.Server, serverSecurity *serial.TypedMessage) uint16 {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	sender, err := engineConfig(profile, netip.MustParseAddr("127.0.0.1")).Outbound[0].SenderSettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	stream := sender.(*proxyman.SenderConfig).StreamSettings
	stream.SecuritySettings = []*serial.TypedMessage{serverSecurity}
	stream.SecurityType = serverSecurity.Type
	_, originPortText, _ := net.SplitHostPort(origin.Listener.Addr().String())
	originPort, _ := strconv.Atoi(originPortText)
	config := &core.Config{
		App:     []*serial.TypedMessage{serial.ToTypedMessage(&xlog.Config{ErrorLogType: xlog.LogType_None, AccessLogType: xlog.LogType_None}), serial.ToTypedMessage(&dispatcher.Config{}), serial.ToTypedMessage(&proxyman.InboundConfig{}), serial.ToTypedMessage(&proxyman.OutboundConfig{})},
		Inbound: []*core.InboundHandlerConfig{{Tag: "test-vless", ReceiverSettings: serial.ToTypedMessage(&proxyman.ReceiverConfig{PortList: &xnet.PortList{Range: []*xnet.PortRange{xnet.SinglePortRange(xnet.Port(port))}}, Listen: xnet.NewIPOrDomain(xnet.LocalHostIP), StreamSettings: stream}), ProxySettings: serial.ToTypedMessage(&vin.Config{Users: []*protocol.User{{Account: serial.ToTypedMessage(&xvless.Account{Id: testID, Flow: strings.TrimSuffix(profile.flow, "-udp443")})}}, Decryption: "none"})}},
		// A freedom outbound exists only in this synthetic localhost server.
		// Production engineConfig has precisely one VLESS outbound.
		Outbound: []*core.OutboundHandlerConfig{{ProxySettings: serial.ToTypedMessage(&freedom.Config{DestinationOverride: &freedom.DestinationOverride{Server: &protocol.ServerEndpoint{Address: xnet.NewIPOrDomain(xnet.LocalHostIP), Port: uint32(originPort)}}, FinalRules: []*freedom.FinalRuleConfig{{Action: freedom.RuleAction_Allow}}})}},
	}
	engineBuildMu.Lock()
	instance, err := core.New(config)
	if err == nil {
		err = instance.Start()
	}
	engineBuildMu.Unlock()
	if err != nil {
		t.Fatalf("local VLESS server: %v", err)
	}
	t.Cleanup(func() { _ = instance.Close() })
	return port
}

func TestActualVLESSHTTPSRoundTripAndDialContextLifetime(t *testing.T) {
	for _, kind := range []string{"raw-tls", "raw-vision", "raw-vision-udp443", "ws-tls", "raw-reality-vision"} {
		t.Run(kind, func(t *testing.T) {
			var reached atomic.Int32
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				fmt.Fprint(w, "verified through real VLESS")
			}))
			origin.TLS = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13, CurvePreferences: []tls.CurveID{tls.X25519}, NextProtos: []string{"h2", "http/1.1"}}
			origin.EnableHTTP2 = true
			origin.StartTLS()
			defer origin.Close()
			certificate := origin.TLS.Certificates[0]
			certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]})
			keyBytes, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
			if err != nil {
				t.Fatal(err)
			}
			keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes})
			extra := "&sni=example.com"
			if kind == "ws-tls" {
				extra += "&path=%2Fvless-socket%3Fed%3D2048&host=example.com"
			}
			raw := testURI(extra)
			if kind == "ws-tls" {
				raw = strings.Replace(raw, "type=raw", "type=ws", 1)
			}
			if kind == "raw-vision" {
				raw += "&flow=xtls-rprx-vision"
			}
			if kind == "raw-vision-udp443" {
				raw += "&flow=xtls-rprx-vision-udp443"
			}
			serverSecurity := serial.ToTypedMessage(&xtls.Config{Certificate: []*xtls.Certificate{{Certificate: certPEM, Key: keyPEM}}, MinVersion: "1.3", MaxVersion: "1.3"})
			if kind == "raw-reality-vision" {
				private, err := ecdh.X25519().GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				raw = "vless://" + testID + "@8.8.8.8:443?type=raw&security=reality&sni=example.com&fp=chrome&flow=xtls-rprx-vision&sid=0011223344556677&pbk=" + base64.RawURLEncoding.EncodeToString(private.PublicKey().Bytes())
				serverSecurity = serial.ToTypedMessage(&reality.Config{Type: "tcp", Dest: origin.Listener.Addr().String(), PrivateKey: private.Bytes(), ServerNames: []string{"example.com"}, ShortIds: [][]byte{{0, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77}}})
				// REALITY normally probes a publicly trusted camouflage target to
				// learn post-handshake record sizes. This synthetic target has a
				// private CA, so seed only its harmless record-size metadata. The
				// actual key/short-ID authentication and TLS handshake still run.
				metadataKey := origin.Listener.Addr().String() + " example.com 2"
				realitylib.GlobalPostHandshakeRecordsLens.Store(metadataKey, []int{})
				t.Cleanup(func() { realitylib.GlobalPostHandshakeRecordsLens.Delete(metadataKey) })
			}
			profile, err := Parse(raw)
			if err != nil {
				t.Fatal(err)
			}
			port := startProtocolServer(t, profile, origin, serverSecurity)
			raw = strings.Replace(raw, "@8.8.8.8:443?", fmt.Sprintf("@8.8.8.8:%d?", port), 1)
			p := NewPool()
			defer p.Close()
			p.resolve = func(context.Context, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
			}
			p.open = func(ctx context.Context, profile Profile, _ netip.Addr) (engine, error) {
				profile.rootCA = certPEM
				return openEngine(ctx, profile, netip.MustParseAddr("127.0.0.1"))
			}
			dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
			conn, err := p.DialContext(dialCtx, raw, "tcp", "example.com:443")
			cancelDial()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// The successful DialContext return detaches caller cancellation. This
			// is required when the parent service cancels its short dial attempt.
			roots := x509.NewCertPool()
			roots.AddCert(origin.Certificate())
			secured := tls.Client(conn, &tls.Config{ServerName: "example.com", RootCAs: roots, MinVersion: tls.VersionTLS13})
			defer secured.Close()
			requestCtx, cancelRequest := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancelRequest()
			closeOnTimeout := context.AfterFunc(requestCtx, func() { secured.Close() })
			defer closeOnTimeout()
			if err := secured.HandshakeContext(requestCtx); err != nil {
				t.Fatalf("inner TLS through %s: %v", kind, err)
			}
			_, err = io.WriteString(secured, "GET /proof HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
			if err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(secured), nil)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(body) != "verified through real VLESS" || reached.Load() != 1 {
				t.Fatalf("real VLESS data proof body=%q reached=%d err=%v", body, reached.Load(), err)
			}
		})
	}
}
