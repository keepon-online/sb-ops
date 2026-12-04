package compiler

import (
	"os"
	"testing"

	serviceprotocol "github.com/keepon-online/sb-ops/internal/service/protocol"
	servicesingbox "github.com/keepon-online/sb-ops/internal/service/singbox"
	serviceuser "github.com/keepon-online/sb-ops/internal/service/user"
)

// externalCheckInput 是外部核验（sing-box check / mihomo -t）共用的全协议
// fixture：7 种协议入站全开 + WARP endpoint + 路由规则/规则集 + typed DNS。
// 保持在两个 dump 测试间单一事实来源——协议字段核验与订阅方言核验必须看
// 到同一份 Input。
func externalCheckInput() Input {
	protocols := []serviceprotocol.Protocol{
		{ID: "vless", Name: "VLESS", Type: serviceprotocol.TypeVLESS, Enabled: true, Listen: "::", ListenPort: 2443, Settings: map[string]any{"tlsMode": "reality", "serverName": "www.apple.com", "realityPrivateKey": "yik4VXbFQIL0HzBC2YaTHM0681f4f__GmIqCNY35Cd0", "realityPublicKey": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8", "shortId": "01234567"}},
		{ID: "vmess", Name: "VMess WS", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2445, Settings: map[string]any{"transport": "ws", "wsPath": "/vm", "wsMaxEarlyData": 2048, "wsEarlyDataHeaderName": "Sec-WebSocket-Protocol"}},
		{ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446, Settings: map[string]any{"serverName": "www.bing.com", "upMbps": 100, "downMbps": 100, "obfsPassword": "obfs-secret"}},
		{ID: "tuic", Name: "TUIC", Type: serviceprotocol.TypeTUIC, Enabled: true, Listen: "::", ListenPort: 2447, Settings: map[string]any{"serverName": "www.bing.com", "congestionControl": "bbr"}},
		{ID: "anytls", Name: "AnyTLS", Type: serviceprotocol.TypeAnyTLS, Enabled: true, Listen: "::", ListenPort: 2448, Settings: map[string]any{"serverName": "www.bing.com"}},
		{ID: "ss", Name: "SS-2022", Type: serviceprotocol.TypeShadowsocks, Enabled: true, Listen: "::", ListenPort: 2444, Settings: map[string]any{"method": "2022-blake3-aes-256-gcm", "password": "d32qMUSzUz9yW8x6kVECeynNN3XsTKSjXwB4BUHaKcs="}},
		{ID: "trojan", Name: "Trojan", Type: serviceprotocol.TypeTrojan, Enabled: true, Listen: "::", ListenPort: 2449, Settings: map[string]any{"tlsMode": "certificate", "serverName": "panel.example.com"}},
	}
	user := serviceuser.ArtifactUser{ID: "user", Name: "checker", Enabled: true}
	device := testDevice("user", "checker-password")
	assignments := map[string]map[string]bool{"user": {"vless": true, "vmess": true, "hy2": true, "tuic": true, "anytls": true, "ss": true, "trojan": true}}
	return Input{
		PublicAddress: "203.0.113.10", TLSCertPath: "/tmp/sb-check/fullchain.pem", TLSKeyPath: "/tmp/sb-check/privkey.pem",
		Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments,
		SingBoxConfig: servicesingbox.Config{
			LogLevel: "info", LogTimestamp: true,
			DNSServers: []servicesingbox.DNSServer{
				{Tag: "bootstrap", Address: "udp://223.5.5.5"},
				{Tag: "remote", Address: "https://dns.google/dns-query", Detour: "warp"},
			}, DNSFinal: "remote",
			ClashAPIEnabled: true, ClashAPIListen: "127.0.0.1:9090", V2RayAPIEnabled: true, V2RayAPIListen: "127.0.0.1:10000", DefaultOutboundTag: "direct",
		},
		ClashAPISecret: "check-secret",
		Outbounds: []servicesingbox.Outbound{
			{ID: "proxy", Tag: "proxy", Type: "socks", Server: "127.0.0.1", ServerPort: 1080, Username: "user"},
			{ID: "warp", Tag: "warp", Type: "warp", Warp: &servicesingbox.WarpSettings{Endpoint: "engage.cloudflareclient.com:2408", PublicKey: "3tl5uEEOhjyjSixpt55tvzbM/D6oO7kJG3ch0OfXzgk=", PrivateKey: "9PRIVf7JLyJ75w6bAbi99HNQcKoqQzt0VNWHT0uVsH0=", IPv4: "172.16.0.2/32", Reserved: []int{1, 2, 3}, MTU: 1408}},
		},
		OutboundPasswords: map[string]string{"proxy": "upstream"},
		RouteRules: []servicesingbox.RouteRule{
			{Name: "domains", Enabled: true, Priority: 10, OutboundTag: "proxy", Conditions: servicesingbox.RouteConditions{Domains: []string{"example.com"}, DomainSuffixes: []string{"example.org"}}},
			{Name: "cidr", Enabled: true, Priority: 20, OutboundTag: "direct", Conditions: servicesingbox.RouteConditions{IPCIDRs: []string{"10.0.0.0/8"}, Ports: []int{443}, Networks: []string{"udp"}, InboundTags: []string{"hy2-in"}}},
			{Name: "ruleset", Enabled: true, Priority: 30, OutboundTag: "warp", Conditions: servicesingbox.RouteConditions{RuleSets: []string{"ads"}}},
			// 仅拦 UDP 的 block 规则编译为规则动作 reject(drop)——与 WARP QUIC 防线同形。
			{Name: "WARP QUIC 拒绝", Enabled: true, Priority: 25, OutboundTag: "block", Conditions: servicesingbox.RouteConditions{RuleSets: []string{"ads"}, Networks: []string{"udp"}, Ports: []int{443}}},
		},
		RuleSets:      []servicesingbox.RuleSet{{Tag: "ads", Format: "binary", URL: "https://example.com/ads.srs", DownloadDetour: "direct"}},
		CacheFilePath: "/tmp/sb-check/cache.db",
	}
}

// TestDumpServerConfigForExternalCheck 供外部 `sing-box check` 字段核验：
// SB_CHECK_DUMP=<path> go test -run TestDumpServerConfigForExternalCheck ./internal/deployment/compiler
// 产出覆盖全协议入站、WARP endpoint、路由规则/规则集、typed DNS 与 experimental 段。
func TestDumpServerConfigForExternalCheck(t *testing.T) {
	dump := os.Getenv("SB_CHECK_DUMP")
	if dump == "" {
		t.Skip("set SB_CHECK_DUMP=<path> to dump the server config")
	}
	result, err := Compile(externalCheckInput())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if err := os.WriteFile(dump, result.ServerConfig, 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}
}

// TestDumpClashSubscriptionForExternalCheck 供外部 `mihomo -t` 订阅方言核验：
// SB_SUB_DUMP=<path> go test -run TestDumpClashSubscriptionForExternalCheck ./internal/deployment/compiler
// 产出全 7 协议节点的 clash.yaml（CI 的 subscription-dialect job 消费同一命令）。
func TestDumpClashSubscriptionForExternalCheck(t *testing.T) {
	dump := os.Getenv("SB_SUB_DUMP")
	if dump == "" {
		t.Skip("set SB_SUB_DUMP=<path> to dump the clash subscription")
	}
	result, err := Compile(externalCheckInput())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if err := os.WriteFile(dump, subscriptionFor(result, "user"), 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}
}
