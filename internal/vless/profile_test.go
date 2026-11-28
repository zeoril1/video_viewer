package vless

import (
	"encoding/base64"
	"strings"
	"testing"
)

const testID = "11111111-2222-4333-8444-555555555555"

func testURI(extra string) string {
	return "vless://" + testID + "@8.8.8.8:443?security=tls&type=raw" + extra
}

func TestParseCanonicalNamesAndRedaction(t *testing.T) {
	p, err := Parse(testURI("&sni=example.com#Example%20node"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Address != "vless://8.8.8.8:443" || strings.Contains(p.Address, testID) || p.Name != "Example node" {
		t.Fatalf("redaction/name mismatch: address=%s name=%s", p.Address, p.Name)
	}
	again, err := Parse(p.URI)
	if err != nil || again.URI != p.URI || again.Name != p.Name {
		t.Fatal("canonical URI did not preserve its name")
	}
	key := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	for _, flow := range []string{"xtls-rprx-vision", "xtls-rprx-vision-udp443"} {
		p, err := Parse("vless://" + testID + "@8.8.8.8:443?security=reality&type=raw&flow=" + flow + "&sni=example.com&fp=chrome&pbk=" + key + "&sid=abcd&spx=%2Fnews")
		if err != nil || p.flow != flow || len(p.shortID) != 8 || p.shortID[0] != 0xab || p.spiderX != "/news" {
			t.Fatalf("REALITY options rejected: %v", err)
		}
	}
	p, err = Parse("vless://" + testID + "@8.8.8.8:443?security=tls&type=ws&sni=example.com&host=cdn.example.com&path=%2Fsocket%3Fed%3D2048&alpn=http%2F1.1")
	if err != nil || p.wsHost != "cdn.example.com" || p.path != "/socket" || p.earlyData != 2048 || len(p.alpn) != 1 {
		t.Fatalf("WS options rejected: %v", err)
	}
}

func TestParseRejectsPrivateUnsupportedAndInsecureWithoutCredentialErrors(t *testing.T) {
	for _, raw := range []string{
		"vless://" + testID + "@127.0.0.1:443?security=tls",
		"vless://" + testID + "@metadata.google.internal:443?security=tls",
		"vless://" + testID + "@10.0.0.1:443?security=tls",
		testURI("&allowInsecure=1"), testURI("&insecure=true"), testURI("&flow=unknown"), testURI("&type=grpc"),
		"vless://" + testID + "@8.8.8.8:443?security=none",
		"vless://" + testID + "@8.8.8.8:443?security=reality&sni=example.com&pbk=bad&fp=unsafe",
		"vless://" + testID + "@8.8.8.8:443?security=tls&type=ws&flow=xtls-rprx-vision",
	} {
		_, err := Parse(raw)
		if err == nil {
			t.Fatal("unsafe or unsupported profile accepted")
		}
		if strings.Contains(err.Error(), testID) || strings.Contains(err.Error(), "vless://") {
			t.Fatal("profile error exposes credentials")
		}
	}
}
