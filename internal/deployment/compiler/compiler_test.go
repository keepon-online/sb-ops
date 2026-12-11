package compiler

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	serviceargo "github.com/keepon-online/sb-ops/internal/service/argo"
	servicepolicy "github.com/keepon-online/sb-ops/internal/service/policy"
	serviceprotocol "github.com/keepon-online/sb-ops/internal/service/protocol"
	servicesingbox "github.com/keepon-online/sb-ops/internal/service/singbox"
	serviceuser "github.com/keepon-online/sb-ops/internal/service/user"
	"gopkg.in/yaml.v3"
)

const (
	testDeviceID   = "11111111-1111-1111-1111-111111111111"
	testDeviceUUID = "00000000-0000-0000-0000-000000000001"
)

// testDevice builds the standard single-device fixture carrying the user's
// credential material.
func testDevice(userID, password string) serviceuser.ArtifactDevice {
	return serviceuser.ArtifactDevice{UserID: userID, DeviceID: testDeviceID, Enabled: true, UUID: testDeviceUUID, Password: password}
}

// subscriptionFor returns the (single-device) subscription content for a user.
func subscriptionFor(result Result, userID string) []byte {
	for _, subscription := range result.Subscriptions {
		if subscription.UserID == userID {
			return subscription.Content
		}
	}
	return nil
}

func TestInputAcceptsPublicHostname(t *testing.T) {
	input := Input{PublicAddress: "panel.example.com"}
	if err := input.Validate(); err != nil {
		t.Fatalf("Validate hostname: %v", err)
	}
	for _, address := range []string{"http://panel.example.com", "panel.example.com:443", "localhost", "127.0.0.1", "10.0.0.1"} {
		input.PublicAddress = address
		if err := input.Validate(); err == nil {
			t.Fatalf("Validate(%q) unexpectedly succeeded", address)
		}
	}
}

func TestInputAllowsPrivateAddressInDevMode(t *testing.T) {
	for _, address := range []string{"192.168.2.166", "127.0.0.1", "10.0.0.1"} {
		input := Input{PublicAddress: address, AllowPrivateAddress: true}
		if err := input.Validate(); err != nil {
			t.Fatalf("dev-mode Validate(%q): %v", address, err)
		}
	}
	// Still rejects malformed input even in dev mode.
	if err := (Input{PublicAddress: "http://192.168.2.166", AllowPrivateAddress: true}).Validate(); err == nil {
		t.Fatal("dev mode accepted malformed public address")
	}
}

func TestCompileEnablesPerUserTrafficStats(t *testing.T) {
	previousNow := inputNow
	inputNow = func() time.Time { return time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { inputNow = previousNow })

	user := serviceuser.ArtifactUser{ID: "user-1", Name: "Subscription User", Enabled: true}
	device := testDevice("user-1", "credential-password")
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		Protocols: []serviceprotocol.Protocol{
			{ID: "vless", Name: "VLESS", Type: serviceprotocol.TypeVLESS, Enabled: true, Listen: "::", ListenPort: 2443, Settings: map[string]any{"tlsMode": "reality", "serverName": "example.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"}},
			{ID: "ss", Name: "SS-2022", Type: serviceprotocol.TypeShadowsocks, Enabled: true, Listen: "::", ListenPort: 2444, Settings: map[string]any{"method": "2022-blake3-aes-256-gcm", "password": "server-password"}},
		},
		Users:         []serviceuser.ArtifactUser{user},
		Devices:       []serviceuser.ArtifactDevice{device},
		UserProtocols: map[string]map[string]bool{"user-1": {"vless": true, "ss": true}},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	var server struct {
		Experimental map[string]any   `json:"experimental"`
		Inbounds     []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	stats := server.Experimental["v2ray_api"].(map[string]any)["stats"].(map[string]any)
	if users := stats["users"].([]any); len(users) != 1 || users[0] != testDeviceID {
		t.Fatalf("V2Ray stats users = %#v, want %q", users, testDeviceID)
	}
	byType := map[string]map[string]any{}
	for _, inbound := range server.Inbounds {
		byType[inbound["type"].(string)] = inbound
	}
	if name := byType["vless"]["users"].([]any)[0].(map[string]any)["name"]; name != testDeviceID {
		t.Fatalf("VLESS user name = %#v, want device ID %q", name, testDeviceID)
	}
	ssUsers := byType["shadowsocks"]["users"].([]any)
	if len(ssUsers) != 1 || ssUsers[0].(map[string]any)["name"] != testDeviceID {
		t.Fatalf("Shadowsocks users = %#v, want device ID %q", ssUsers, testDeviceID)
	}
	digest := sha256.Sum256([]byte(device.Password))
	wantUserKey := base64.StdEncoding.EncodeToString(digest[:])
	if password := ssUsers[0].(map[string]any)["password"]; password != wantUserKey {
		t.Fatalf("Shadowsocks user password = %#v, want derived subscription credential", password)
	}
	var subscription struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(subscriptionFor(result, user.ID), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	serverKey := "server-password"
	for _, proxy := range subscription.Proxies {
		if proxy["type"] == "ss" && proxy["password"] != serverKey+":"+wantUserKey {
			t.Fatalf("Shadowsocks subscription password = %#v, want composite server:user key", proxy["password"])
		}
	}
}

func TestCompileClashSubscriptionIncludesCommonRules(t *testing.T) {
	previousNow := inputNow
	inputNow = func() time.Time { return time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { inputNow = previousNow })

	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		Protocols: []serviceprotocol.Protocol{{
			ID: "ss", Name: "SS", Type: serviceprotocol.TypeShadowsocks, Enabled: true, Listen: "::", ListenPort: 2444,
			Settings: map[string]any{"method": "2022-blake3-aes-128-gcm", "password": "test-password"},
		}},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "credential-password")},
		UserProtocols: map[string]map[string]bool{"user": {"ss": true}},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	rawSub := subscriptionFor(result, "user")
	var subscription map[string]any
	if err := yaml.Unmarshal(rawSub, &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	rawYAML := string(rawSub)
	if strings.Contains(rawYAML, `\U0001F680`) || strings.Contains(rawYAML, `\U0001F6E1`) {
		t.Fatalf("subscription contains escaped unicode: %s", rawYAML)
	}
	if !strings.Contains(rawYAML, "🚀 节点选择") || !strings.Contains(rawYAML, "🛡️ 故障转移") {
		t.Fatalf("subscription missing literal emoji: %s", rawYAML)
	}
	if subscription["port"] != 7890 || subscription["socks-port"] != 7891 {
		t.Fatalf("ports = %#v, want HTTP 7890 and SOCKS 7891", subscription)
	}
	if _, ok := subscription["mixed-port"]; ok {
		t.Fatalf("subscription must use separate HTTP and SOCKS ports: %#v", subscription)
	}
	dns := subscription["dns"].(map[string]any)
	if dns["enhanced-mode"] != "fake-ip" || dns["respect-rules"] != true || !reflect.DeepEqual(dns["nameserver"], []any{"https://120.53.53.53/dns-query", "https://223.5.5.5/dns-query"}) {
		t.Fatalf("dns = %#v", dns)
	}
	// DNS 段必须自足：明文引导服务器让域名 DoH 在 TUN 下可解析（客户端 DNS
	// 覆写关闭时订阅是唯一事实来源），fake-ip-filter 保护内网/NTP 不进代理。
	if !reflect.DeepEqual(dns["default-nameserver"], []any{"223.5.5.5", "119.29.29.29"}) {
		t.Fatalf("default-nameserver = %#v", dns["default-nameserver"])
	}
	bootstrap := dns["proxy-server-nameserver"]
	if !reflect.DeepEqual(bootstrap, []any{"223.5.5.5", "119.29.29.29"}) {
		t.Fatalf("proxy-server-nameserver = %#v", bootstrap)
	}
	policy, ok := dns["nameserver-policy"].(map[string]any)
	if !ok {
		t.Fatalf("nameserver-policy = %#v", dns["nameserver-policy"])
	}
	for _, key := range []string{"geosite:cn", "geosite:private", "geosite:geolocation-!cn"} {
		if _, ok := policy[key]; !ok {
			t.Fatalf("nameserver-policy missing key %q: %#v", key, policy)
		}
	}
	if _, combined := policy["geosite:cn,private"]; combined {
		t.Fatalf("nameserver-policy must not use combined keys: %#v", policy)
	}
	filter, ok := dns["fake-ip-filter"].([]any)
	if !ok || len(filter) == 0 {
		t.Fatalf("fake-ip-filter = %#v", dns["fake-ip-filter"])
	}
	filterSet := make(map[any]bool, len(filter))
	for _, entry := range filter {
		filterSet[entry] = true
	}
	for _, want := range []string{"+.lan", "+.local", "+.home.arpa", "msftconnecttest.com"} {
		if !filterSet[want] {
			t.Fatalf("fake-ip-filter missing %q: %#v", want, filter)
		}
	}
	providers := subscription["rule-providers"].(map[string]any)
	if len(providers) != 39 {
		t.Fatalf("rule providers = %#v, want 39 providers", providers)
	}
	// 上游文件名与规则集名不一致的几个：按名字拼 URL 时上游 404、provider
	// 永不就绪（客户端每次启动都等它超时），文件名映射必须钉住。
	for name, want := range map[string]map[string]any{
		"category-ads-all": {"behavior": "domain", "format": "mrs", "path": "./ruleset/category-ads-all.mrs", "url": "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/category-ads-all.mrs"},
		"applemusic":       {"behavior": "domain", "format": "mrs", "path": "./ruleset/applemusic.mrs", "url": "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/apple-music.mrs"},
		"proxy":            {"behavior": "domain", "format": "mrs", "path": "./ruleset/proxy.mrs", "url": "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geosite/category-vpnservices.mrs"},
		"google-ip":        {"behavior": "ipcidr", "format": "mrs", "path": "./ruleset/google-ip.mrs", "url": "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geoip/google.mrs"},
		"telegram-ip":      {"behavior": "ipcidr", "format": "mrs", "path": "./ruleset/telegram-ip.mrs", "url": "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/meta/geo/geoip/telegram.mrs"},
		"claude":           {"behavior": "classical", "format": "yaml", "path": "./ruleset/claude.yaml", "url": "https://raw.githubusercontent.com/blackmatrix7/ios_rule_script/master/rule/Clash/Claude/Claude.yaml"},
	} {
		provider, ok := providers[name].(map[string]any)
		if !ok || provider["type"] != "http" || provider["interval"] != 86400 || provider["proxy"] != clashProxyGroup {
			t.Fatalf("rule provider %q = %#v", name, provider)
		}
		for field, expected := range want {
			if provider[field] != expected {
				t.Fatalf("rule provider %q field %s = %#v, want %#v", name, field, provider[field], expected)
			}
		}
	}
	groups := subscription["proxy-groups"].([]any)
	if len(groups) != 20 {
		t.Fatalf("proxy groups = %#v, want 20 groups", groups)
	}
	byName := map[string]map[string]any{}
	for _, value := range groups {
		group := value.(map[string]any)
		byName[group["name"].(string)] = group
	}
	if group := byName[clashProxyGroup]; group["type"] != "select" || !reflect.DeepEqual(group["proxies"], []any{clashFallbackGroup, clashAutoGroup, "SS", "DIRECT", "REJECT"}) {
		t.Fatalf("node selector = %#v", group)
	}
	if group := byName[clashAutoGroup]; group["type"] != "url-test" || !reflect.DeepEqual(group["proxies"], []any{"SS"}) || group["url"] != "https://www.gstatic.com/generate_204" || group["interval"] != 60 || group["tolerance"] != 80 || group["lazy"] != true {
		t.Fatalf("automatic selector = %#v", group)
	}
	if group := byName[clashFallbackGroup]; group["type"] != "fallback" || !reflect.DeepEqual(group["proxies"], []any{"SS"}) || group["url"] != "https://www.gstatic.com/generate_204" || group["interval"] != 60 || group["timeout"] != 3000 || group["lazy"] != true {
		t.Fatalf("fallback selector = %#v", group)
	}
	// 非 UDP 协议（SS）不产出 UDP 通道组；全部节点组平铺裸节点。
	if _, exists := byName[clashUDPGroup]; exists {
		t.Fatalf("无 UDP 原生节点时不应输出 %s 组", clashUDPGroup)
	}
	if group := byName[clashAllNodesGroup]; group["type"] != "select" || !reflect.DeepEqual(group["proxies"], []any{"SS"}) {
		t.Fatalf("all-nodes selector = %#v", group)
	}
	for _, name := range []string{clashAdsGroup, clashAIGroup, clashBilibiliGroup, clashYouTubeGroup, clashGoogleGroup, clashPrivateGroup, clashChinaGroup, clashTelegramGroup, clashGitHubGroup, clashMicrosoftGroup, clashAppleGroup, clashSocialGroup, clashStreamingGroup, clashEducationGroup, clashServiceGroup, clashFinalGroup} {
		group := byName[name]
		if group["type"] != "select" {
			t.Fatalf("category selector %q = %#v", name, group)
		}
	}

	rules := subscription["rules"].([]any)
	actualRules := make([]string, len(rules))
	for i, rule := range rules {
		actualRules[i] = rule.(string)
	}
	wantRules := append([]string{"DOMAIN,panel.example.com,DIRECT", "IP-CIDR,1.1.1.1/32,DIRECT,no-resolve"}, defaultClashRules()...)

	if !reflect.DeepEqual(actualRules, wantRules) || !containsRule(actualRules, "RULE-SET,category-ads-all,"+clashAdsGroup) || !containsRule(actualRules, "RULE-SET,cn,"+clashChinaGroup+",no-resolve") || actualRules[len(actualRules)-1] != "MATCH,"+clashFinalGroup {
		t.Fatalf("rules = %#v", actualRules)
	}
}

func TestClashRulesPinPanelAddressDirect(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Enabled: true}
	input := func(address string) Input {
		return Input{PublicAddress: address, UserPolicies: map[string]map[string]bool{"user": {}}}
	}
	// public_address 为域名：一条 DIRECT，不重复。
	domainRules, err := clashRules(input("panel.example.com"), user)
	if err != nil {
		t.Fatalf("clashRules(domain): %v", err)
	}
	if domainRules[0] != "DOMAIN,panel.example.com,DIRECT" || domainRules[1] == "DOMAIN,panel.example.com,DIRECT" || domainRules[len(domainRules)-1] != "MATCH,"+clashFinalGroup {
		t.Fatalf("domain rules = %#v, want single panel DIRECT first and MATCH last", domainRules)
	}
	// public_address 为 IP 且未配置 panel_domain：只有 IP-CIDR，不得出现任何硬编码域名。
	ipRules, err := clashRules(input("203.0.113.7"), user)
	if err != nil {
		t.Fatalf("clashRules(ip): %v", err)
	}
	if ipRules[0] != "IP-CIDR,203.0.113.7/32,DIRECT,no-resolve" {
		t.Fatalf("ip rules = %#v, want panel IP-CIDR first", ipRules)
	}
	// public_address 为 IP 且配置 panel_domain：域名钉最前 + IP-CIDR 次之。
	combinedInput := input("203.0.113.7")
	combinedInput.PanelDomain = "panel.example.com"
	combinedRules, err := clashRules(combinedInput, user)
	if err != nil {
		t.Fatalf("clashRules(ip+domain): %v", err)
	}
	if combinedRules[0] != "DOMAIN,panel.example.com,DIRECT" || combinedRules[1] != "IP-CIDR,203.0.113.7/32,DIRECT,no-resolve" {
		t.Fatalf("combined rules = %#v, want domain then IP-CIDR", combinedRules)
	}
	// public_address 为 IP、配置 panel_domain 且配置独立 subscription_url_base：订阅域名最前、面板次之、IP-CIDR 第三。
	subURLInput := input("203.0.113.7")
	subURLInput.PanelDomain = "panel.example.com"
	subURLInput.SubscriptionURLBase = "https://sub.example.com:8443"
	subRules, err := clashRules(subURLInput, user)
	if err != nil {
		t.Fatalf("clashRules(subURL): %v", err)
	}
	if subRules[0] != "DOMAIN,sub.example.com,DIRECT" || subRules[1] != "DOMAIN,panel.example.com,DIRECT" || subRules[2] != "IP-CIDR,203.0.113.7/32,DIRECT,no-resolve" {
		t.Fatalf("subRules = %#v, want sub domain, panel domain, then IP-CIDR", subRules)
	}
	// subscription_url_base 主机为 IPv6 字面量时钉 IP-CIDR6，而非 DOMAIN。
	subURLInput.SubscriptionURLBase = "https://[2001:db8::1]:8443"
	v6Rules, err := clashRules(subURLInput, user)
	if err != nil {
		t.Fatalf("clashRules(subURL-v6): %v", err)
	}
	if v6Rules[0] != "IP-CIDR6,2001:db8::1/128,DIRECT,no-resolve" {
		t.Fatalf("v6 rules = %#v, want IP-CIDR6 first", v6Rules)
	}
	// 有策略规则的订阅同样把面板地址钉在最前，避免被用户规则覆盖。
	policyInput := Input{PublicAddress: "panel.example.com", UserPolicies: map[string]map[string]bool{"user": {"p1": true}}}
	policyInput.Policies = []servicepolicy.Policy{{ID: "p1", Name: "custom", Enabled: true, DefaultAction: "proxy"}}
	policyInput.PolicyRules = map[string][]servicepolicy.Rule{"p1": {{Name: "内网直连", Enabled: true, Action: "direct", Conditions: servicepolicy.Conditions{Domains: []string{"corp.example.com"}}}}}
	policyRules, err := clashRules(policyInput, user)
	if err != nil {
		t.Fatalf("clashRules(policy): %v", err)
	}
	if policyRules[0] != "DOMAIN,panel.example.com,DIRECT" || policyRules[1] != "DOMAIN,corp.example.com,DIRECT" {
		t.Fatalf("policy rules = %#v, want panel DIRECT before user rules", policyRules)
	}
}

func containsRule(rules []string, want string) bool {
	return slices.Contains(rules, want)
}

func TestClashRulesUseAssignedPolicy(t *testing.T) {
	rules, err := clashRules(Input{
		PublicAddress: "203.0.113.7", PanelDomain: "panel.example.com",
		Policies: []servicepolicy.Policy{{ID: "default", Name: "Clash 默认分流", Enabled: true, DefaultAction: "proxy"}},
		PolicyRules: map[string][]servicepolicy.Rule{"default": {
			{Name: "AI", Enabled: true, Action: "proxy", Conditions: servicepolicy.Conditions{RuleSets: []string{"openai", "claude"}}},
			{Name: "China", Enabled: true, Action: "direct", Conditions: servicepolicy.Conditions{RuleSets: []string{"china"}}},
			{Name: "Private provider", Enabled: true, Action: "proxy", NoResolve: true, Conditions: servicepolicy.Conditions{RuleSets: []string{"private"}}},
			{Name: "Private", Enabled: true, Action: "direct", NoResolve: true, Conditions: servicepolicy.Conditions{IPCIDRs: []string{"10.0.0.0/8"}}},
		}},
		UserPolicies: map[string]map[string]bool{"user": {"default": true}},
	}, serviceuser.ArtifactUser{ID: "user"})
	if err != nil {
		t.Fatalf("compile policy rules: %v", err)
	}
	// 策略默认动作=代理时 MATCH 指向漏网之鱼（其首项即节点选择，默认行为
	// 等价，客户端可单独控制漏网流量）。
	want := []string{"DOMAIN,panel.example.com,DIRECT", "IP-CIDR,203.0.113.7/32,DIRECT,no-resolve", "RULE-SET,openai," + clashAIGroup, "RULE-SET,claude," + clashAIGroup, "RULE-SET,china,DIRECT", "RULE-SET,private," + clashPrivateGroup + ",no-resolve", "IP-CIDR,10.0.0.0/8,DIRECT,no-resolve", "MATCH," + clashFinalGroup}
	if !reflect.DeepEqual(rules, want) {
		t.Fatalf("rules = %#v, want %#v", rules, want)
	}
}

func TestCompileShadowsocksSubscription(t *testing.T) {
	previousNow := inputNow
	inputNow = func() time.Time { return time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { inputNow = previousNow })

	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		Protocols: []serviceprotocol.Protocol{{
			ID: "ss", Name: "SS-2022", Type: serviceprotocol.TypeShadowsocks, Enabled: true, Listen: "::", ListenPort: 2444,
			Settings: map[string]any{"method": "2022-blake3-aes-128-gcm", "password": "test-password"},
		}},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "credential-password")},
		UserProtocols: map[string]map[string]bool{"user": {"ss": true}},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	var server map[string]any
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	if server["experimental"].(map[string]any)["clash_api"].(map[string]any)["external_controller"] != "127.0.0.1:9090" {
		t.Fatalf("Clash API is not enabled for traffic collection: %#v", server["experimental"])
	}
	inbound := server["inbounds"].([]any)[0].(map[string]any)
	if inbound["type"] != "shadowsocks" || inbound["listen_port"] != float64(2444) || inbound["method"] != "2022-blake3-aes-128-gcm" {
		t.Fatalf("unexpected Shadowsocks inbound: %#v", inbound)
	}

	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	proxy := subscription["proxies"].([]any)[0].(map[string]any)
	if proxy["type"] != "ss" || proxy["cipher"] != "2022-blake3-aes-128-gcm" || proxy["port"] != 2444 {
		t.Fatalf("unexpected Shadowsocks proxy: %#v", proxy)
	}
	digest := sha256.Sum256([]byte("credential-password"))
	// SS-2022 多用户：客户端密码 = 服务端密钥:派生用户密钥。
	wantPassword := "test-password:" + base64.StdEncoding.EncodeToString(digest[:16])
	if !strings.Contains(string(subscriptionFor(result, "user")), "password: "+wantPassword) {
		t.Fatal("subscription is missing the composite Shadowsocks 2022 password")
	}
}

func TestCompileLegacyProtocolSet(t *testing.T) {
	previousNow := inputNow
	inputNow = func() time.Time { return time.Date(2026, 7, 18, 0, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { inputNow = previousNow })

	protocols := []serviceprotocol.Protocol{
		{ID: "vless", Name: "VLESS", Type: serviceprotocol.TypeVLESS, Enabled: true, Listen: "::", ListenPort: 2443, Settings: map[string]any{"tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"}},
		{ID: "vmess", Name: "VMess WS", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2445, Settings: map[string]any{"transport": "ws", "wsPath": "/legacy-vm", "wsMaxEarlyData": 2048, "wsEarlyDataHeaderName": "Sec-WebSocket-Protocol"}},
		{ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446, Settings: map[string]any{"serverName": "www.bing.com", "upMbps": 100, "downMbps": 100}},
		{ID: "tuic", Name: "TUIC", Type: serviceprotocol.TypeTUIC, Enabled: true, Listen: "::", ListenPort: 2447, Settings: map[string]any{"serverName": "www.bing.com", "congestionControl": "bbr"}},
		{ID: "anytls", Name: "AnyTLS", Type: serviceprotocol.TypeAnyTLS, Enabled: true, Listen: "::", ListenPort: 2448, Settings: map[string]any{"serverName": "www.bing.com"}},
	}
	user := serviceuser.ArtifactUser{ID: "user", Name: "legacy", Enabled: true}
	device := testDevice("user", "legacy-password")
	assignments := map[string]map[string]bool{"user": {"vless": true, "vmess": true, "hy2": true, "tuic": true, "anytls": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", TLSCertPath: "/etc/sb/tls/fullchain.pem", TLSKeyPath: "/etc/sb/tls/privkey.pem", Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}

	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	if len(server.Inbounds) != 5 {
		t.Fatalf("inbounds = %d, want 5", len(server.Inbounds))
	}
	byType := map[string]map[string]any{}
	for _, inbound := range server.Inbounds {
		byType[inbound["type"].(string)] = inbound
	}
	vmess := byType["vmess"]
	transport := vmess["transport"].(map[string]any)
	if transport["type"] != "ws" || transport["path"] != "/legacy-vm" || transport["max_early_data"] != float64(2048) {
		t.Fatalf("unexpected VMess transport: %#v", transport)
	}
	for _, kind := range []string{"hysteria2", "tuic"} {
		tls := byType[kind]["tls"].(map[string]any)
		if tls["alpn"].([]any)[0] != "h3" {
			t.Fatalf("%s tls ALPN = %#v, want h3", kind, tls["alpn"])
		}
	}
	if byType["tuic"]["users"].([]any)[0].(map[string]any)["password"] != "legacy-password" {
		t.Fatalf("TUIC does not use the user password: %#v", byType["tuic"])
	}
	if byType["anytls"]["users"].([]any)[0].(map[string]any)["password"] != "legacy-password" {
		t.Fatalf("AnyTLS does not use the user password: %#v", byType["anytls"])
	}

	var subscription struct {
		Proxies []map[string]any `yaml:"proxies"`
		// mihomo 已移除的全局项：残留只换来内核启动的一条 error。
		GlobalClientFingerprint string `yaml:"global-client-fingerprint"`
	}
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	if len(subscription.Proxies) != 5 {
		t.Fatalf("subscription proxies = %d, want 5", len(subscription.Proxies))
	}
	proxies := map[string]map[string]any{}
	for _, proxy := range subscription.Proxies {
		proxies[proxy["type"].(string)] = proxy
	}
	if proxies["vmess"]["ws-opts"].(map[string]any)["path"] != "/legacy-vm" {
		t.Fatalf("VMess subscription path = %#v", proxies["vmess"])
	}
	if proxies["tuic"]["congestion-controller"] != "bbr" || proxies["tuic"]["skip-cert-verify"] != false {
		t.Fatalf("unexpected TUIC subscription: %#v", proxies["tuic"])
	}
	if proxies["anytls"]["password"] != "legacy-password" || proxies["anytls"]["skip-cert-verify"] != false {
		t.Fatalf("unexpected AnyTLS subscription: %#v", proxies["anytls"])
	}
	// uTLS 指纹逐节点输出：做 TLS 握手的节点自带 chrome；明文（vmess ws）
	// 与 QUIC（hysteria2/tuic，不走 uTLS）节点不带。
	for typ, want := range map[string]bool{"vless": true, "anytls": true, "vmess": false, "hysteria2": false, "tuic": false} {
		if got := proxies[typ]["client-fingerprint"] == "chrome"; got != want {
			t.Fatalf("%s client-fingerprint = %#v, want chrome=%v", typ, proxies[typ]["client-fingerprint"], want)
		}
	}
	if subscription.GlobalClientFingerprint != "" {
		t.Fatalf("subscription must not emit the removed global-client-fingerprint: %q", subscription.GlobalClientFingerprint)
	}
}

func TestCompileUsesProtocolCertificatePaths(t *testing.T) {
	certificateID := "certificate-1"
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		TLSCertPath:   "/etc/sb/tls/fallback-cert.pem",
		TLSKeyPath:    "/etc/sb/tls/fallback-key.pem",
		CertificatePaths: map[string]CertificatePaths{certificateID: {
			CertificatePath: "/etc/sing-box/certificates/certificate-1/2/cert.pem",
			KeyPath:         "/etc/sing-box/certificates/certificate-1/2/key.pem",
		}},
		Protocols: []serviceprotocol.Protocol{{
			ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446,
			CertificateID: &certificateID, Settings: map[string]any{"serverName": "panel.example.com", "upMbps": 100, "downMbps": 100},
		}},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	tls := server.Inbounds[0]["tls"].(map[string]any)
	if tls["certificate_path"] != "/etc/sing-box/certificates/certificate-1/2/cert.pem" || tls["key_path"] != "/etc/sing-box/certificates/certificate-1/2/key.pem" {
		t.Fatalf("TLS paths = %#v", tls)
	}
}

// TestCompileRendersHysteria2Obfs 验证 hy2 混淆密码在服务端与订阅两侧的
// 渲染：配置时服务端 inbound 带 obfs 段（sing-box 结构体形态）、订阅带扁平
// obfs/obfs-password（mihomo 方言）；留空则两侧均不输出该字段。
func TestCompileRendersHysteria2Obfs(t *testing.T) {
	compile := func(settings map[string]any) Result {
		t.Helper()
		certificateID := "cert-1"
		result, err := Compile(Input{
			PublicAddress: "1.1.1.1",
			TLSCertPath:   "/etc/sb/tls/fallback-cert.pem", TLSKeyPath: "/etc/sb/tls/fallback-key.pem",
			CertificatePaths: map[string]CertificatePaths{certificateID: {CertificatePath: "/c.pem", KeyPath: "/k.pem"}},
			Protocols: []serviceprotocol.Protocol{{
				ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446,
				CertificateID: &certificateID, Settings: settings,
			}},
			Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
			Devices:       []serviceuser.ArtifactDevice{testDevice("user", "p")},
			UserProtocols: map[string]map[string]bool{"user": {"hy2": true}},
		})
		if err != nil {
			t.Fatalf("compile: %v", err)
		}
		return result
	}

	withObfs := compile(map[string]any{"serverName": "panel.example.com", "obfsPassword": "s3cret"})
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(withObfs.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	obfs := server.Inbounds[0]["obfs"].(map[string]any)
	if obfs["type"] != "salamander" || obfs["password"] != "s3cret" {
		t.Fatalf("server obfs = %#v", obfs)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(withObfs, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	proxy := subscription["proxies"].([]any)[0].(map[string]any)
	if proxy["obfs"] != "salamander" || proxy["obfs-password"] != "s3cret" {
		t.Fatalf("subscription obfs = %#v / %#v", proxy["obfs"], proxy["obfs-password"])
	}

	without := compile(map[string]any{"serverName": "panel.example.com"})
	var serverPlain struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(without.ServerConfig, &serverPlain); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	if _, exists := serverPlain.Inbounds[0]["obfs"]; exists {
		t.Fatalf("未配置混淆密码时不应输出 obfs 段: %#v", serverPlain.Inbounds[0]["obfs"])
	}
	var subscriptionPlain map[string]any
	if err := yaml.Unmarshal(subscriptionFor(without, "user"), &subscriptionPlain); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	if _, exists := subscriptionPlain["proxies"].([]any)[0].(map[string]any)["obfs"]; exists {
		t.Fatal("未配置混淆密码时订阅不应输出 obfs 字段")
	}
}

func TestValidateRejectsTUICUDPPortCollision(t *testing.T) {
	err := (Input{PublicAddress: "1.1.1.1", TLSCertPath: "cert.pem", TLSKeyPath: "key.pem", Protocols: []serviceprotocol.Protocol{
		{ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, ListenPort: 2446},
		{ID: "tuic", Name: "TUIC", Type: serviceprotocol.TypeTUIC, Enabled: true, ListenPort: 2446},
	}}).Validate()
	if err == nil || !strings.Contains(err.Error(), "相同的 udp:") {
		t.Fatalf("Validate error = %v, want UDP port collision", err)
	}
}

func TestValidateRejectsTrojanRealityWithoutPrivateKey(t *testing.T) {
	err := (Input{PublicAddress: "1.1.1.1", Protocols: []serviceprotocol.Protocol{{
		ID: "trojan", Name: "Trojan", Type: serviceprotocol.TypeTrojan, Enabled: true, ListenPort: 3001,
		Settings: map[string]any{"tlsMode": "reality", "serverName": "apple.com"},
	}}}).Validate()
	if err == nil || !strings.Contains(err.Error(), "realityPrivateKey") {
		t.Fatalf("Validate error = %v, want missing realityPrivateKey", err)
	}
}

func TestCompileRendersVLESSTransportAndVMessTLS(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Name: "legacy", Enabled: true}
	device := testDevice("user", "p")
	protocols := []serviceprotocol.Protocol{
		{ID: "vless", Name: "VLESS grpc", Type: serviceprotocol.TypeVLESS, Enabled: true, ListenPort: 2443, Settings: map[string]any{"transport": "grpc", "grpcServiceName": "Tun", "tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567", "handshakeServerPort": 8443}},
		{ID: "vmess", Name: "VMess tls", Type: serviceprotocol.TypeVMess, Enabled: true, ListenPort: 2445, Settings: map[string]any{"transport": "ws", "wsPath": "/vm", "tlsMode": "certificate", "serverName": "panel.example.com"}},
	}
	assignments := map[string]map[string]bool{"user": {"vless": true, "vmess": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", TLSCertPath: "/tls/cert.pem", TLSKeyPath: "/tls/key.pem", Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	byType := map[string]map[string]any{}
	for _, inbound := range server.Inbounds {
		byType[inbound["type"].(string)] = inbound
	}
	vless := byType["vless"]
	if transport := vless["transport"].(map[string]any); transport["type"] != "grpc" || transport["service_name"] != "Tun" {
		t.Fatalf("vless transport = %#v", vless["transport"])
	}
	reality := vless["tls"].(map[string]any)["reality"].(map[string]any)
	if port := reality["handshake"].(map[string]any)["server_port"]; port != float64(8443) {
		t.Fatalf("reality handshake port = %#v", port)
	}
	vmess := byType["vmess"]
	if tls, ok := vmess["tls"].(map[string]any); !ok || tls["enabled"] != true || tls["server_name"] != "panel.example.com" {
		t.Fatalf("vmess tls = %#v", vmess["tls"])
	}
}

func TestCompileRendersTrojan(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Name: "u", Enabled: true}
	device := testDevice("user", "pw")
	protocols := []serviceprotocol.Protocol{
		{ID: "trojan", Name: "Trojan", Type: serviceprotocol.TypeTrojan, Enabled: true, ListenPort: 3001, Settings: map[string]any{"tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"}},
	}
	assignments := map[string]map[string]bool{"user": {"trojan": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", TLSCertPath: "/tls/cert.pem", TLSKeyPath: "/tls/key.pem", Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	byType := map[string]map[string]any{}
	for _, inbound := range server.Inbounds {
		byType[inbound["type"].(string)] = inbound
	}
	if byType["trojan"] == nil {
		t.Fatalf("missing trojan inbound: %#v", byType)
	}
}

func TestCompileTrojanRenderedInSubscription(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Name: "u", Enabled: true}
	device := testDevice("user", "pw")
	protocol := serviceprotocol.Protocol{
		ID: "trojan", Name: "Trojan", Type: serviceprotocol.TypeTrojan, Enabled: true, ListenPort: 3001,
		Settings: map[string]any{"tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"},
	}
	assignments := map[string]map[string]bool{"user": {"trojan": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", Protocols: []serviceprotocol.Protocol{protocol}, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var subscription struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	if len(subscription.Proxies) != 1 || subscription.Proxies[0]["type"] != "trojan" {
		t.Fatalf("subscription proxies = %#v, want one trojan", subscription.Proxies)
	}
	if opts := subscription.Proxies[0]["reality-opts"]; opts == nil {
		t.Fatalf("trojan reality-opts missing: %#v", subscription.Proxies[0])
	}
}

func TestVLESSTransportReflectedInSubscriptionAndFlow(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Name: "u", Enabled: true}
	device := testDevice("user", "pw")
	protocols := []serviceprotocol.Protocol{
		{ID: "grpc", Name: "VLESS grpc", Type: serviceprotocol.TypeVLESS, Enabled: true, ListenPort: 2443, Settings: map[string]any{"transport": "grpc", "grpcServiceName": "Tun", "tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"}},
	}
	assignments := map[string]map[string]bool{"user": {"grpc": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	users := server.Inbounds[0]["users"].([]any)[0].(map[string]any)
	if _, hasFlow := users["flow"]; hasFlow {
		t.Fatalf("grpc VLESS should not carry tcp-only flow: %#v", users)
	}
	var subscription struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	proxy := subscription.Proxies[0]
	if proxy["network"] != "grpc" || proxy["grpc-opts"].(map[string]any)["grpc-service-name"] != "Tun" {
		t.Fatalf("grpc subscription proxy = %#v", proxy)
	}
	if _, hasFlow := proxy["flow"]; hasFlow {
		t.Fatalf("grpc subscription should not carry flow: %#v", proxy)
	}
}

func TestCompileDerivesUniqueInboundTags(t *testing.T) {
	user := serviceuser.ArtifactUser{ID: "user", Name: "u", Enabled: true}
	device := testDevice("user", "pw")
	protocols := []serviceprotocol.Protocol{
		{ID: "h1", Name: "h2", Type: serviceprotocol.TypeHysteria2, Enabled: true, ListenPort: 2443, Settings: map[string]any{"serverName": "www.bing.com"}},
		{ID: "h2", Name: "h22", Type: serviceprotocol.TypeHysteria2, Enabled: true, ListenPort: 2444, Settings: map[string]any{"serverName": "www.bing.com"}},
	}
	assignments := map[string]map[string]bool{"user": {"h1": true, "h2": true}}
	result, err := Compile(Input{PublicAddress: "1.1.1.1", TLSCertPath: "/tls/cert.pem", TLSKeyPath: "/tls/key.pem", Protocols: protocols, Users: []serviceuser.ArtifactUser{user}, Devices: []serviceuser.ArtifactDevice{device}, UserProtocols: assignments})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var server struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	tags := map[string]bool{}
	for _, inbound := range server.Inbounds {
		tag := inbound["tag"].(string)
		if tags[tag] {
			t.Fatalf("duplicate inbound tag %q", tag)
		}
		tags[tag] = true
	}
	if !tags["hysteria2-h2"] || !tags["hysteria2-h22"] {
		t.Fatalf("unexpected tags: %#v", tags)
	}
}

func TestCompileRendersArgoSubscriptionNodes(t *testing.T) {
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		Protocols: []serviceprotocol.Protocol{{
			ID: "vm", Name: "VMess", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2096,
			Settings: map[string]any{"transport": "ws", "wsPath": "/argo"},
		}},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "credential-password")},
		UserProtocols: map[string]map[string]bool{"user": {"vm": true}},
		ArgoTunnels: []serviceargo.Tunnel{
			{ID: "t3", Name: "优选", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "vm", AssignedDomain: "tunnel.example.com", PreferredAddress: "preferred.example.net"},
			{ID: "t1", Name: "重复协议", Enabled: true, Mode: serviceargo.ModeTemporary, ProtocolID: "vm", AssignedDomain: "random-word.trycloudflare.com"},
			{ID: "t2", Name: "未就绪", Enabled: true, Mode: serviceargo.ModeTemporary, ProtocolID: "vm"},
		},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	proxies := subscription["proxies"].([]any)
	if len(proxies) != 2 { // 原生 vmess + 唯一一条已就绪隧道
		t.Fatalf("proxies = %#v", proxies)
	}
	byName := map[string]map[string]any{}
	for _, item := range proxies {
		proxy := item.(map[string]any)
		byName[proxy["name"].(string)] = proxy
	}
	preferred := byName["VMess Argo"]
	if preferred == nil {
		t.Fatalf("argo node missing: %#v", byName)
	}
	if preferred["server"] != "preferred.example.net" || preferred["port"] != 443 || preferred["tls"] != true || preferred["servername"] != "tunnel.example.com" {
		t.Fatalf("preferred argo node = %#v", preferred)
	}
	ws := preferred["ws-opts"].(map[string]any)
	if ws["path"] != "/argo" || ws["headers"].(map[string]any)["Host"] != "tunnel.example.com" {
		t.Fatalf("ws opts = %#v", ws)
	}
	// 隧道节点做 TLS 握手（CF 边缘终结），指纹随节点自带；原生明文节点不带。
	if preferred["client-fingerprint"] != "chrome" {
		t.Fatalf("argo node must carry its own uTLS fingerprint: %#v", preferred)
	}
	if _, ok := byName["VMess"]["client-fingerprint"]; ok {
		t.Fatalf("plaintext vmess node must not carry a fingerprint: %#v", byName["VMess"])
	}
	if len(byName) != 2 { // 未就绪与重复协议的隧道都不该再产出节点
		t.Fatalf("names = %#v", byName)
	}
	// 原生节点必须保留在最前。
	if proxies[0].(map[string]any)["name"] != "VMess" {
		t.Fatalf("native node = %#v", proxies[0])
	}
}

func TestCompileArgoOnlyHidesDirectSubscriptionNode(t *testing.T) {
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		PanelDomain:   "panel.example.com",
		Protocols: []serviceprotocol.Protocol{{
			ID: "vm", Name: "VMess", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2096,
			Settings: map[string]any{"transport": "ws", "wsPath": "/argo", "argoOnly": true},
		}},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "credential-password")},
		UserProtocols: map[string]map[string]bool{"user": {"vm": true}},
		ArgoTunnels: []serviceargo.Tunnel{
			{ID: "t1", Name: "主隧道", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "vm", AssignedDomain: "tunnel.example.com"},
		},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	proxies := subscription["proxies"].([]any)
	if len(proxies) != 1 || proxies[0].(map[string]any)["name"] != "VMess Argo" {
		t.Fatalf("argo-only proxies = %#v", proxies)
	}
	// 直连节点消失后，代理组不允许残留对它的悬空引用（mihomo -t 会拒载）。
	proxyNames := map[string]bool{}
	for _, item := range proxies {
		proxyNames[item.(map[string]any)["name"].(string)] = true
	}
	groups := subscription["proxy-groups"].([]any)
	groupNames := map[string]bool{}
	for _, raw := range groups {
		groupNames[raw.(map[string]any)["name"].(string)] = true
	}
	for _, raw := range groups {
		group := raw.(map[string]any)
		for _, member := range group["proxies"].([]any) {
			name, _ := member.(string)
			if !proxyNames[name] && !groupNames[name] && name != "DIRECT" && name != "REJECT" {
				t.Fatalf("group %s 引用了不存在的节点 %q", group["name"], name)
			}
		}
		// 自动选择剔除 Argo 的前提是有直连节点可选：只剩隧道节点时保留，
		// 否则 url-test 组为空。
		if group["name"] == clashAutoGroup && !reflect.DeepEqual(group["proxies"], []any{"VMess Argo"}) {
			t.Fatalf("argo-only 自动选择组 = %#v", group["proxies"])
		}
	}
	// 入站必须仍在服务端配置里——cloudflared 的后端就指到它，且收口回环
	// （公网端口关闭，主动探测无从下手；cloudflared 回源与拨测本就打
	// 127.0.0.1，不受影响）。
	var serverConfig struct {
		Inbounds []struct {
			Listen     string `json:"listen"`
			ListenPort int    `json:"listen_port"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(result.ServerConfig, &serverConfig); err != nil {
		t.Fatalf("parse server config: %v", err)
	}
	found := false
	for _, inbound := range serverConfig.Inbounds {
		if inbound.ListenPort == 2096 {
			found = true
			if inbound.Listen != "127.0.0.1" {
				t.Fatalf("argo-only 入站应监听回环，实际 listen=%q", inbound.Listen)
			}
		}
	}
	if !found {
		t.Fatalf("argo-only 入站未编译进服务端配置: %s", result.ServerConfig)
	}
}

// TestSubscriptionUDPGroupMembers 与大流量组首插：UDP 通道组只收 UDP 原生
// 直连节点（hysteria2/tuic），Argo 节点（udp:false，且 url-test 判活走 TCP
// 会误选）与 TCP 协议一律不入；油管/流媒体组首插 hysteria2 作默认。
func TestSubscriptionUDPGroupMembers(t *testing.T) {
	certificateID := "cert-1"
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		TLSCertPath:   "/etc/sb/tls/fallback-cert.pem", TLSKeyPath: "/etc/sb/tls/fallback-key.pem",
		CertificatePaths: map[string]CertificatePaths{certificateID: {CertificatePath: "/c.pem", KeyPath: "/k.pem"}},
		Protocols: []serviceprotocol.Protocol{
			{ID: "hy2", Name: "hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446, CertificateID: &certificateID, Settings: map[string]any{"serverName": "panel.example.com"}},
			{ID: "tuic", Name: "tuic", Type: serviceprotocol.TypeTUIC, Enabled: true, Listen: "::", ListenPort: 2447, CertificateID: &certificateID, Settings: map[string]any{"serverName": "panel.example.com", "congestionControl": "bbr"}},
			{ID: "vm", Name: "vmess-ws", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2445, Settings: map[string]any{"transport": "ws", "wsPath": "/vm", "argoOnly": true}},
			{ID: "vless", Name: "vless-reality", Type: serviceprotocol.TypeVLESS, Enabled: true, Listen: "::", ListenPort: 2443, Settings: map[string]any{"transport": "tcp", "tlsMode": "reality", "serverName": "www.apple.com", "realityPrivateKey": "yik4VXbFQIL0HzBC2YaTHM0681f4f__GmIqCNY35Cd0", "realityPublicKey": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8", "shortId": "01234567"}},
		},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "p")},
		UserProtocols: map[string]map[string]bool{"user": {"hy2": true, "tuic": true, "vm": true, "vless": true}},
		ArgoTunnels: []serviceargo.Tunnel{
			{ID: "t1", Name: "主隧道", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "vm", AssignedDomain: "tunnel.example.com"},
		},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	byName := map[string]map[string]any{}
	for _, value := range subscription["proxy-groups"].([]any) {
		group := value.(map[string]any)
		byName[group["name"].(string)] = group
	}
	udpGroup, ok := byName[clashUDPGroup]
	if !ok {
		t.Fatalf("缺少 %s 组", clashUDPGroup)
	}
	if !reflect.DeepEqual(udpGroup["proxies"], []any{"hysteria2", "tuic"}) {
		t.Fatalf("UDP 组成员 = %#v（Argo/reality/vmess 不得混入）", udpGroup["proxies"])
	}
	if youtube := byName[clashYouTubeGroup]; !reflect.DeepEqual(youtube["proxies"].([]any)[0], "hysteria2") {
		t.Fatalf("油管组应首插 hysteria2: %#v", youtube["proxies"])
	}
	if streaming := byName[clashStreamingGroup]; !reflect.DeepEqual(streaming["proxies"].([]any)[0], "hysteria2") {
		t.Fatalf("流媒体组应首插 hysteria2: %#v", streaming["proxies"])
	}
	// 故障转移按穿透优先级排序：hy2 → 其余 UDP（tuic）→ 普通直连 → Argo 兜底。
	fallback := byName[clashFallbackGroup]
	if !reflect.DeepEqual(fallback["proxies"], []any{"hysteria2", "tuic", "vless-reality", "vmess-ws Argo"}) {
		t.Fatalf("fallback 优先级排序 = %#v", fallback["proxies"])
	}
	// url-test 测不出 Argo 与直连的吞吐差（同一出口、握手延迟同量级）：自动
	// 选择只收直连节点，Argo 仍留在手动选择的平铺组里。
	if auto := byName[clashAutoGroup]; !reflect.DeepEqual(auto["proxies"], []any{"hysteria2", "tuic", "vless-reality"}) {
		t.Fatalf("自动选择组成员 = %#v（Argo 不得混入）", auto["proxies"])
	}
	if all := byName[clashAllNodesGroup]; !reflect.DeepEqual(all["proxies"], []any{"hysteria2", "tuic", "vless-reality", "vmess-ws Argo"}) {
		t.Fatalf("全部节点组成员 = %#v（Argo 必须保留）", all["proxies"])
	}
}

// TestSubscriptionAutoGroupPrefersUDPNodes Compile 按名字典序排节点，TCP 节点
// 名字排在前时（生产的 anytls 即如此），自动选择仍须把 UDP 原生节点排到
// 最前：mihomo 的 url-test 首轮测速前落在列表首项，之后只有别的节点快出
// 超过 tolerance 才换人——首项是 TCP 节点的话，跨境链路的丢包重传全部落在
// 业务流上。
func TestSubscriptionAutoGroupPrefersUDPNodes(t *testing.T) {
	certificateID := "cert-1"
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		TLSCertPath:   "/etc/sb/tls/fallback-cert.pem", TLSKeyPath: "/etc/sb/tls/fallback-key.pem",
		CertificatePaths: map[string]CertificatePaths{certificateID: {CertificatePath: "/c.pem", KeyPath: "/k.pem"}},
		Protocols: []serviceprotocol.Protocol{
			{ID: "hy2", Name: "hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, Listen: "::", ListenPort: 2446, CertificateID: &certificateID, Settings: map[string]any{"serverName": "panel.example.com"}},
			{ID: "tuic", Name: "tuic", Type: serviceprotocol.TypeTUIC, Enabled: true, Listen: "::", ListenPort: 2447, CertificateID: &certificateID, Settings: map[string]any{"serverName": "panel.example.com", "congestionControl": "bbr"}},
			{ID: "vm", Name: "vmess-ws", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2445, Settings: map[string]any{"transport": "ws", "wsPath": "/vm", "argoOnly": true}},
			{ID: "vless", Name: "a-tcp", Type: serviceprotocol.TypeVLESS, Enabled: true, Listen: "::", ListenPort: 2443, Settings: map[string]any{"transport": "tcp", "tlsMode": "reality", "serverName": "www.apple.com", "realityPrivateKey": "yik4VXbFQIL0HzBC2YaTHM0681f4f__GmIqCNY35Cd0", "realityPublicKey": "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8", "shortId": "01234567"}},
		},
		Users:         []serviceuser.ArtifactUser{{ID: "user", Name: "test", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("user", "p")},
		UserProtocols: map[string]map[string]bool{"user": {"hy2": true, "tuic": true, "vm": true, "vless": true}},
		ArgoTunnels: []serviceargo.Tunnel{
			{ID: "t1", Name: "主隧道", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "vm", AssignedDomain: "tunnel.example.com"},
		},
	})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "user"), &subscription); err != nil {
		t.Fatalf("parse subscription: %v", err)
	}
	for _, value := range subscription["proxy-groups"].([]any) {
		group := value.(map[string]any)
		if group["name"] != clashAutoGroup {
			continue
		}
		members := group["proxies"].([]any)
		if members[0] != "hysteria2" {
			t.Fatalf("自动选择组首项 = %v（应为最抗丢包的 hysteria2）", members[0])
		}
		// 与故障转移同一优先级（去掉 Argo）：hy2 → 其余 UDP → 普通直连。
		if !reflect.DeepEqual(members, []any{"hysteria2", "tuic", "a-tcp"}) {
			t.Fatalf("自动选择组成员 = %#v", members)
		}
		return
	}
	t.Fatalf("缺少 %s 组", clashAutoGroup)
}

// TestInputValidateRejectsArgoOnlyWithoutTunnel argoOnly 而无绑定它的启用
// 隧道 = 订阅无节点且入站收口回环，协议完全不可达——编译校验拒绝；隧道
// 存在但停用同样拒绝（配置意图层面自洽，运行态归 argo manager）。
func TestInputValidateRejectsArgoOnlyWithoutTunnel(t *testing.T) {
	base := Input{
		PublicAddress: "1.1.1.1",
		Protocols: []serviceprotocol.Protocol{{
			ID: "vm", Name: "VMess", Type: serviceprotocol.TypeVMess, Enabled: true, Listen: "::", ListenPort: 2096,
			Settings: map[string]any{"transport": "ws", "wsPath": "/argo", "argoOnly": true},
		}},
	}
	cases := map[string][]serviceargo.Tunnel{
		"无隧道":    nil,
		"隧道未启用":  {{ID: "t1", Enabled: false, Mode: serviceargo.ModeToken, ProtocolID: "vm"}},
		"隧道绑定其它": {{ID: "t1", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "other"}},
	}
	for name, tunnels := range cases {
		input := base
		input.ArgoTunnels = tunnels
		if err := input.Validate(); err == nil || !strings.Contains(err.Error(), "仅经 Argo 隧道暴露") {
			t.Fatalf("%s: err=%v", name, err)
		}
	}
	input := base
	input.ArgoTunnels = []serviceargo.Tunnel{{ID: "t1", Enabled: true, Mode: serviceargo.ModeToken, ProtocolID: "vm"}}
	if err := input.Validate(); err != nil {
		t.Fatalf("存在启用隧道时不应拒绝: %v", err)
	}
}

func TestInputValidateRejectsDanglingRuleSetDetour(t *testing.T) {
	input := Input{PublicAddress: "panel.example.com", RuleSets: []servicesingbox.RuleSet{{Tag: "openai", Format: "binary", URL: "https://example.com/openai.srs", DownloadDetour: "warp"}}}
	if err := input.Validate(); err == nil || !strings.Contains(err.Error(), "下载出站") {
		t.Fatalf("err=%v, want dangling download detour error", err)
	}
	input.RuleSets[0].DownloadDetour = "direct"
	if err := input.Validate(); err != nil {
		t.Fatalf("builtin detour should validate: %v", err)
	}
}

func TestCompileRendersTCPListenOptionsAndHysteriaOptions(t *testing.T) {
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		TLSCertPath:   "/tls/cert.pem",
		TLSKeyPath:    "/tls/key.pem",
		Protocols: []serviceprotocol.Protocol{
			{
				ID: "vless", Name: "VLESS", Type: serviceprotocol.TypeVLESS, Enabled: true, ListenPort: 10001,
				Settings: map[string]any{"transport": "tcp", "tlsMode": "reality", "serverName": "apple.com", "realityPrivateKey": "private", "realityPublicKey": "public", "shortId": "01234567"},
			},
			{
				ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, ListenPort: 10002,
				Settings: map[string]any{"serverName": "apple.com", "upMbps": 100, "downMbps": 100, "password": "pw", "ignoreClientBandwidth": true},
			},
		},
		Users:         []serviceuser.ArtifactUser{{ID: "u1", Name: "user1", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("u1", "pw")},
		UserProtocols: map[string]map[string]bool{"u1": {"vless": true, "hy2": true}},
	})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	var server map[string]any
	if err := json.Unmarshal(result.ServerConfig, &server); err != nil {
		t.Fatalf("unmarshal server config: %v", err)
	}
	inbounds := server["inbounds"].([]any)
	byTag := map[string]map[string]any{}
	for _, raw := range inbounds {
		inbound := raw.(map[string]any)
		byTag[inbound["tag"].(string)] = inbound
	}
	vless := byTag["vless"]
	if vless == nil || vless["tcp_fast_open"] != true || vless["tcp_keep_alive"] != "15s" || vless["tcp_keep_alive_interval"] != "15s" {
		t.Fatalf("vless tcp listen options = %#v", vless)
	}
	hy2 := byTag["hysteria2"]
	if hy2 == nil || hy2["ignore_client_bandwidth"] != true {
		t.Fatalf("hy2 ignore_client_bandwidth = %#v", hy2)
	}
}

func TestCompileHysteria2PortHoppingSubscription(t *testing.T) {
	result, err := Compile(Input{
		PublicAddress: "1.1.1.1",
		TLSCertPath:   "/tls/cert.pem",
		TLSKeyPath:    "/tls/key.pem",
		Protocols: []serviceprotocol.Protocol{
			{
				ID: "hy2", Name: "Hysteria2", Type: serviceprotocol.TypeHysteria2, Enabled: true, ListenPort: 10002,
				Settings: map[string]any{
					"serverName": "apple.com", "upMbps": 200, "downMbps": 500, "password": "pw",
					"portHopFrom": 20000, "portHopTo": 30000, "hopInterval": 25,
				},
			},
		},
		Users:         []serviceuser.ArtifactUser{{ID: "u1", Name: "user1", Enabled: true}},
		Devices:       []serviceuser.ArtifactDevice{testDevice("u1", "pw")},
		UserProtocols: map[string]map[string]bool{"u1": {"hy2": true}},
	})
	if err != nil {
		t.Fatalf("compile failed: %v", err)
	}
	var subscription map[string]any
	if err := yaml.Unmarshal(subscriptionFor(result, "u1"), &subscription); err != nil {
		t.Fatalf("unmarshal subscription: %v", err)
	}
	proxies := subscription["proxies"].([]any)
	if len(proxies) != 1 {
		t.Fatalf("proxies len = %d, want 1", len(proxies))
	}
	hy2Node := proxies[0].(map[string]any)
	if hy2Node["ports"] != "20000-30000" || hy2Node["hop-interval"] != 25 {
		t.Fatalf("hy2Node port hopping = %#v, want ports: 20000-30000, hop-interval: 25", hy2Node)
	}
}

func TestUnescapeYAMLUnicode(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "no escape sequence",
			in:   "name: 节点选择\ntype: select\n",
			want: "name: 节点选择\ntype: select\n",
		},
		{
			name: "rocket emoji",
			in:   "name: \"\\U0001F680 节点选择\"\n",
			want: "name: \"🚀 节点选择\"\n",
		},
		{
			name: "shield emoji with variation selector",
			in:   "name: \"\\U0001F6E1️ 故障转移\"\n",
			want: "name: \"🛡️ 故障转移\"\n",
		},
		{
			name: "escaped backslash before U",
			in:   "name: \"\\\\U0001F680\"\n",
			want: "name: \"\\\\U0001F680\"\n",
		},
		{
			name: "outside double quotes ignored",
			in:   "literal: \\U0001F680\n",
			want: "literal: \\U0001F680\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := string(unescapeYAMLUnicode([]byte(tc.in)))
			if got != tc.want {
				t.Errorf("unescapeYAMLUnicode(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
