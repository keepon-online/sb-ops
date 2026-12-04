package singbox

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/sagernet/sing-box/common/srs"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
)

// gfeCIDRs 覆盖全部检测锚点所在的 Google 前端段。
var gfeCIDRs = []string{
	"142.250.0.0/15", "172.217.0.0/16", "173.194.0.0/16", "74.125.0.0/16",
	"216.58.192.0/19", "64.233.160.0/19", "108.177.0.0/17", "209.85.128.0/17",
}

// serveRuleSet 用官方 srs 编码器本地生成二进制规则集并由 httptest 提供，
// 让评估器的规则集匹配不触网。
func serveRuleSet(t *testing.T, rules ...option.HeadlessRule) string {
	t.Helper()
	var buf bytes.Buffer
	if err := srs.Write(&buf, option.PlainRuleSet{Rules: rules}, 1); err != nil {
		t.Fatalf("write rule set: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func cidrRuleSet(cidrs ...string) option.HeadlessRule {
	return option.HeadlessRule{Type: C.RuleTypeDefault, DefaultOptions: option.DefaultHeadlessRule{IPCIDR: cidrs}}
}

func mustCreateRule(t *testing.T, service *Service, input RouteRuleWriteInput) RouteRule {
	t.Helper()
	rule, err := service.CreateRule(t.Context(), input)
	if err != nil {
		t.Fatalf("create rule %q: %v", input.Name, err)
	}
	return rule
}

func newWarpMasqueService(t *testing.T) *Service {
	t.Helper()
	service, _ := newTestService(t)
	if _, err := service.CreateOutbound(t.Context(), OutboundWriteInput{Type: OutboundTypeSOCKS, Tag: WarpMasqueOutboundTag, Server: "127.0.0.1", ServerPort: 40000}); err != nil {
		t.Fatalf("create warp-masque outbound: %v", err)
	}
	return service
}

// pointRuleSet 把规则集改指本地地址（评估器按 URL 缓存，换 URL 即重新拉取）。
func pointRuleSet(t *testing.T, service *Service, tag, url string) {
	t.Helper()
	sets, err := service.ListRuleSets(t.Context())
	if err != nil {
		t.Fatalf("list rule sets: %v", err)
	}
	for _, set := range sets {
		if set.Tag != tag {
			continue
		}
		if _, err := service.UpdateRuleSet(t.Context(), RuleSetWriteInput{ID: set.ID, Revision: set.Revision, Tag: set.Tag, Format: set.Format, URL: url, DownloadDetour: set.DownloadDetour}); err != nil {
			t.Fatalf("point rule set %q to local: %v", tag, err)
		}
		return
	}
	t.Fatalf("rule set %q not found", tag)
}

func mustBypass(t *testing.T, service *Service) WarpQUICBypassResult {
	t.Helper()
	result, err := service.WarpQUICBypass(t.Context())
	if err != nil {
		t.Fatalf("WarpQUICBypass: %v", err)
	}
	return result
}

func TestWarpQUICBypassNotEvaluatedWithoutWarpRule(t *testing.T) {
	service, _ := newTestService(t)
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{}) {
		t.Fatalf("result = %#v, want zero value without warp-masque rules", result)
	}
	if _, err := service.CreateOutbound(t.Context(), OutboundWriteInput{Type: OutboundTypeSOCKS, Tag: WarpMasqueOutboundTag, Server: "127.0.0.1", ServerPort: 40000}); err != nil {
		t.Fatalf("create outbound: %v", err)
	}
	// 指向其它出站的规则不触发评估。
	if _, err := service.CreateOutbound(t.Context(), OutboundWriteInput{Type: OutboundTypeSOCKS, Tag: "clean", Server: "127.0.0.1", ServerPort: 1080}); err != nil {
		t.Fatalf("create clean outbound: %v", err)
	}
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "其它规则", Enabled: true, Priority: 10, Conditions: RouteConditions{DomainSuffixes: []string{"google.com"}}, OutboundTag: "clean"})
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{}) {
		t.Fatalf("result = %#v, want zero value when no rule targets warp-masque", result)
	}
	// 停用的 warp 规则同样不算。
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "停用", Enabled: false, Priority: 20, Conditions: RouteConditions{DomainSuffixes: []string{"google.com"}}, OutboundTag: WarpMasqueOutboundTag})
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{}) {
		t.Fatalf("result = %#v, want zero value when the warp rule is disabled", result)
	}
}

func TestWarpQUICBypassDetectsLeak(t *testing.T) {
	service := newWarpMasqueService(t)
	// 2026-12 线上形态：只有域名规则把 Google 送给 WARP，裸 IP 的 QUIC 落到默认出站。
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "Google 域名走 WARP", Enabled: true, Priority: 10, Conditions: RouteConditions{DomainSuffixes: []string{"google.com", "youtube.com"}}, OutboundTag: WarpMasqueOutboundTag})
	result := mustBypass(t, service)
	want := WarpQUICBypassResult{Evaluated: true, Bypassed: true, OutboundTag: "direct", Anchor: warpQUICAnchors[0]}
	if result != want {
		t.Fatalf("result = %#v, want %#v", result, want)
	}
}

func TestWarpQUICBypassProtectedByRejectRule(t *testing.T) {
	service := newWarpMasqueService(t)
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "Google 域名走 WARP", Enabled: true, Priority: 20, Conditions: RouteConditions{DomainSuffixes: []string{"google.com"}}, OutboundTag: WarpMasqueOutboundTag})
	// 端口不对的拒绝规则不算保护。
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "端口不对", Enabled: true, Priority: 10, Conditions: RouteConditions{IPCIDRs: gfeCIDRs, Networks: []string{"udp"}, Ports: []int{80}}, OutboundTag: "block"})
	if result := mustBypass(t, service); !result.Bypassed {
		t.Fatalf("result = %#v, want bypass with a wrong-port reject rule", result)
	}
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "Google QUIC 拒绝", Enabled: true, Priority: 15, Conditions: RouteConditions{IPCIDRs: gfeCIDRs, Networks: []string{"udp"}, Ports: []int{443}}, OutboundTag: "block"})
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true}) {
		t.Fatalf("result = %#v, want protected", result)
	}
}

func TestWarpQUICBypassProtectedWhenRoutedToWarp(t *testing.T) {
	service := newWarpMasqueService(t)
	// 全量规则把 QUIC 也送进 warp-masque：链路不转发 UDP，QUIC 照样失败并回退 TCP。
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "全部走 WARP", Enabled: true, Priority: 10, Conditions: RouteConditions{}, OutboundTag: WarpMasqueOutboundTag})
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true}) {
		t.Fatalf("result = %#v, want protected via warp-masque", result)
	}
}

func TestWarpQUICBypassWithGuardRuleSet(t *testing.T) {
	service := newWarpMasqueService(t)
	mustCreateRule(t, service, RouteRuleWriteInput{Name: "Google 域名走 WARP", Enabled: true, Priority: 10, Conditions: RouteConditions{DomainSuffixes: []string{"google.com"}}, OutboundTag: WarpMasqueOutboundTag})
	if _, err := service.CreateRuleSet(t.Context(), RuleSetWriteInput{Tag: "google-ip", Format: "binary", URL: serveRuleSet(t, cidrRuleSet(gfeCIDRs...))}); err != nil {
		t.Fatalf("create rule set: %v", err)
	}
	mustCreateRule(t, service, RouteRuleWriteInput{Name: WarpQUICGuardRuleName, Enabled: true, Priority: 5, Conditions: RouteConditions{RuleSets: []string{"google-ip"}, Networks: []string{"udp"}, Ports: []int{443}}, OutboundTag: "block"})
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true}) {
		t.Fatalf("result = %#v, want protected by rule set", result)
	}
	// 部分覆盖：报出第一个未被覆盖的锚点，而不是因为有一半命中就当受保护。
	pointRuleSet(t, service, "google-ip", serveRuleSet(t, cidrRuleSet("142.250.0.0/15")))
	result := mustBypass(t, service)
	want := WarpQUICBypassResult{Evaluated: true, Bypassed: true, OutboundTag: "direct", Anchor: warpQUICAnchors[1]}
	if result != want {
		t.Fatalf("result = %#v, want %#v", result, want)
	}
	// 规则集拉取失败：不下结论也不告警。
	pointRuleSet(t, service, "google-ip", serveStatus(t, http.StatusNotFound))
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true, Unknown: true}) {
		t.Fatalf("result = %#v, want unknown on fetch failure", result)
	}
}

func serveStatus(t *testing.T, status int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestApplyAIUnlockTemplateAddsQUICGuardForWarpMasque(t *testing.T) {
	service := newWarpMasqueService(t)
	rule, guard, err := service.ApplyAIUnlockTemplate(t.Context(), WarpMasqueOutboundTag)
	if err != nil {
		t.Fatalf("apply template: %v", err)
	}
	if guard == nil {
		t.Fatal("QUIC guard = nil, want the template to create it for warp-masque")
	}
	if guard.Name != WarpQUICGuardRuleName || guard.OutboundTag != "block" || !guard.Enabled {
		t.Fatalf("guard = %#v", guard)
	}
	if want := (RouteConditions{RuleSets: []string{"google-ip"}, Networks: []string{"udp"}, Ports: []int{443}}); !reflect.DeepEqual(guard.Conditions, want) {
		t.Fatalf("guard conditions = %#v, want %#v", guard.Conditions, want)
	}
	// 排在「AI 解锁」规则之前：先拦 QUIC，再让域名规则把流量交给链路。
	if rule.Priority != 10 || guard.Priority != 9 {
		t.Fatalf("priorities = ai %d / guard %d, want 10 / 9", rule.Priority, guard.Priority)
	}
	sets, err := service.ListRuleSets(t.Context())
	if err != nil {
		t.Fatalf("list rule sets: %v", err)
	}
	found := false
	for _, set := range sets {
		if set.Tag == "google-ip" {
			found = set.URL == warpQUICGuardRuleSetURL
		}
	}
	if !found {
		t.Fatalf("google-ip rule set missing or wrong URL: %#v", sets)
	}
	// 默认 URL 指向 GitHub，评估会触网；AI 规则集与防线规则集都改指本地夹具。
	pointAIRuleSetsToLocal(t, service)
	pointRuleSet(t, service, "google-ip", serveRuleSet(t, cidrRuleSet(gfeCIDRs...)))
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true}) {
		t.Fatalf("result = %#v, want protected after template", result)
	}
	// 重复应用：已受保护，不重复创建也不改动防线。
	_, again, err := service.ApplyAIUnlockTemplate(t.Context(), WarpMasqueOutboundTag)
	if err != nil {
		t.Fatalf("re-apply template: %v", err)
	}
	if again != nil {
		t.Fatalf("guard = %#v, want nil when already protected", again)
	}
	rules, err := service.ListRules(t.Context())
	if err != nil {
		t.Fatalf("list rules: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %d, want 2 (template must not duplicate the guard)", len(rules))
	}
	// 管理员停用防线后再应用模板：原地修复而不是另建一条。
	if _, err := service.UpdateRule(t.Context(), RouteRuleWriteInput{ID: guard.ID, Revision: guard.Revision, Name: guard.Name, Enabled: false, Priority: guard.Priority, Conditions: guard.Conditions, OutboundTag: guard.OutboundTag}); err != nil {
		t.Fatalf("disable guard: %v", err)
	}
	if result := mustBypass(t, service); !result.Bypassed {
		t.Fatalf("result = %#v, want bypass once the guard is disabled", result)
	}
	_, healed, err := service.ApplyAIUnlockTemplate(t.Context(), WarpMasqueOutboundTag)
	if err != nil {
		t.Fatalf("heal via template: %v", err)
	}
	if healed == nil || healed.ID != guard.ID || !healed.Enabled {
		t.Fatalf("healed guard = %#v, want the same rule re-enabled", healed)
	}
	if result := mustBypass(t, service); result != (WarpQUICBypassResult{Evaluated: true}) {
		t.Fatalf("result = %#v, want protected after healing", result)
	}
}

// pointAIRuleSetsToLocal 把模板的三个 geosite 规则集改指本地纯域名夹具：对
// IP 锚点恒不命中，评估不会触网。
func pointAIRuleSetsToLocal(t *testing.T, service *Service) {
	t.Helper()
	url := serveRuleSet(t, option.HeadlessRule{Type: C.RuleTypeDefault, DefaultOptions: option.DefaultHeadlessRule{DomainSuffix: []string{"openai.com", "anthropic.com", "gemini.google.com"}}})
	for _, tag := range AIRuleSetTags() {
		pointRuleSet(t, service, tag, url)
	}
}

func TestQuicGuardPriority(t *testing.T) {
	rule := func(name string, priority int, outbound string) RouteRule {
		return RouteRule{Name: name, Enabled: true, Priority: priority, OutboundTag: outbound}
	}
	cases := []struct {
		name  string
		rules []RouteRule
		want  int
	}{
		{"空表追加", nil, 10},
		{"warp 规则在 10 → 9", []RouteRule{rule("私网", 5, "block"), rule("AI", 10, WarpMasqueOutboundTag)}, 9},
		{"号码被占则下移", []RouteRule{rule("私网", 5, "block"), rule("别的", 9, "direct"), rule("AI", 10, WarpMasqueOutboundTag)}, 8},
		{"取所有 warp 规则里最小的", []RouteRule{rule("AI", 20, WarpMasqueOutboundTag), rule("自定义", 12, WarpMasqueOutboundTag)}, 11},
		{"warp 规则在 0 无空位则追加", []RouteRule{rule("AI", 0, WarpMasqueOutboundTag)}, 10},
		{"修复时忽略自身旧号码", []RouteRule{rule("AI", 10, WarpMasqueOutboundTag), rule(WarpQUICGuardRuleName, 30, "block")}, 9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quicGuardPriority(tc.rules); got != tc.want {
				t.Fatalf("quicGuardPriority = %d, want %d", got, tc.want)
			}
		})
	}
}
