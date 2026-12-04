package singbox

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/keepon-online/sb-ops/internal/service/common"
)

// WarpMasqueOutboundTag 是官方 cloudflare-warp 客户端 proxy 模式本地 SOCKS 的
// 约定出站 tag（warphealth 探测门控与 QUIC 防线共用）。该链路只转发 TCP：
// warp-svc 的 SOCKS5 对 UDP ASSOCIATE 回「command not supported」（2026-12
// 生产实测）。
const WarpMasqueOutboundTag = "warp-masque"

// WarpQUICGuardRuleName 是「AI 解锁」模板拥有的 Google QUIC 拒绝规则名，
// 重复应用模板时原地更新。
const WarpQUICGuardRuleName = "WARP QUIC 拒绝"

// Google 自有网段规则集（MetaCubeX geoip google）。拦截面偏宽是有意取舍：
// 该集合含整个 GCP 段，托管其上的第三方站点经此也会失去 HTTP/3（自动回退
// TCP，不影响可用性）；反过来漏掉任何 Google 段，落在该段的服务就会继续
// 以 QUIC 直连被判 CN 区。
const (
	warpQUICGuardRuleSetTag = "google-ip"
	warpQUICGuardRuleSetURL = "https://raw.githubusercontent.com/MetaCubeX/meta-rules-dat/sing/geo/geoip/google.srs"
)

// warpQUICAnchors 是 QUIC 绕过检测用的 Google 前端锚点 IP，分布在不同 GFE
// 段：任一锚点的 UDP/443 会落到非拦截、非 WARP 的出站即判定绕过。
var warpQUICAnchors = []string{
	"142.250.185.174", "172.217.16.100", "173.194.219.100", "74.125.130.100",
	"216.58.212.174", "64.233.166.100", "108.177.122.94", "209.85.202.100",
}

// WarpQUICBypassResult 是一次 Google QUIC 绕过检测的结论。
type WarpQUICBypassResult struct {
	Evaluated   bool   // false：没有启用规则指向 warp-masque，防线无从谈起
	Bypassed    bool   // 至少一个锚点的 QUIC 流会落到非拦截、非 WARP 的出站
	Unknown     bool   // 存在无法判定的锚点（规则集拉取失败等）且未发现绕过
	OutboundTag string // Bypassed 时：会命中的出站
	Anchor      string // Bypassed 时：首个绕过的锚点
}

// WarpQUICBypass 用路由评估器模拟「裸 Google 前端 IP 的 UDP/443」的匹配结果
// （与 dry-run 同源，含规则集下载匹配）。
//
// 背景：浏览器对 Google 优先走 HTTP/3（QUIC），而这些 UDP 流到达服务端时是
// 裸 IP——客户端 fake-ip 模式下浏览器自带 DoH 拿到真实 IP，QUIC 的
// ClientHello 因后量子密钥交换分片、客户端嗅探不出域名；域名规则命中不了，
// 流量落到默认出站直连，Google 看到的是 VPS 真实 IP（判 CN 区）。WARP 链路
// 又不转发 UDP，所以唯一出路是拒绝 Google IP 段的 QUIC、让浏览器回退到带
// 域名的 TCP。warphealth 的链路探测走的是「TCP + 域名」路径，永远进得了
// WARP，对这种「流量根本没进 WARP」的失效全盲（2026-12 生产：两天换四次
// 出口无效、面板全程绿）。
func (s *Service) WarpQUICBypass(ctx context.Context) (WarpQUICBypassResult, error) {
	rules, err := s.store.ListRules(ctx)
	if err != nil {
		return WarpQUICBypassResult{}, err
	}
	if !slices.ContainsFunc(rules, routesToWarpMasque) {
		return WarpQUICBypassResult{}, nil
	}
	return s.evaluateQUICBypass(ctx, rules)
}

func routesToWarpMasque(rule RouteRule) bool {
	return rule.Enabled && rule.OutboundTag == WarpMasqueOutboundTag
}

// evaluateQUICBypass 不做「是否有规则指向 warp-masque」的门控，按入参规则表
// 逐锚点模拟；模板预检用它（即将新建的规则本身就把流量送往 warp-masque）。
func (s *Service) evaluateQUICBypass(ctx context.Context, rules []RouteRule) (WarpQUICBypassResult, error) {
	config, err := s.GetConfig(ctx)
	if err != nil {
		return WarpQUICBypassResult{}, err
	}
	final := config.DefaultOutboundTag
	if final == "" {
		final = "direct"
	}
	ruleSets, err := s.store.ListRuleSets(ctx)
	if err != nil {
		return WarpQUICBypassResult{}, err
	}
	urls := make(map[string]string, len(ruleSets))
	for _, ruleSet := range ruleSets {
		urls[ruleSet.Tag] = ruleSet.URL
	}
	result := WarpQUICBypassResult{Evaluated: true}
	for _, anchor := range warpQUICAnchors {
		evaluation := evaluate(ctx, s.ruleSets, urls, rules, final, DryRunInput{Host: anchor, Port: 443, Network: "udp"})
		// 命中拦截即受保护；命中 warp-masque 同样受保护——链路不转发 UDP，
		// QUIC 在 SOCKS 握手处失败，浏览器照样回退 TCP。
		if evaluation.OutboundTag == "block" || evaluation.OutboundTag == WarpMasqueOutboundTag {
			continue
		}
		if slices.ContainsFunc(evaluation.Trace, func(step Evaluation) bool { return step.Status == "unknown" }) {
			// 有规则无法本地评估（规则集拉取失败、geoip/geosite 条件）：不下结论。
			result.Unknown = true
			continue
		}
		result.Bypassed, result.OutboundTag, result.Anchor = true, evaluation.OutboundTag, anchor
		return result, nil
	}
	return result, nil
}

// ensureWarpQUICGuard 新建（或原地修复）「WARP QUIC 拒绝」规则及其 google-ip
// 规则集，返回落地后的规则。
func (s *Service) ensureWarpQUICGuard(ctx context.Context) (*RouteRule, error) {
	if err := s.ensureRuleSet(ctx, warpQUICGuardRuleSetTag, warpQUICGuardRuleSetURL); err != nil {
		return nil, err
	}
	conditions := RouteConditions{RuleSets: []string{warpQUICGuardRuleSetTag}, Networks: []string{"udp"}, Ports: []int{443}}
	rules, err := s.store.ListRules(ctx)
	if err != nil {
		return nil, err
	}
	priority := quicGuardPriority(rules)
	for _, rule := range rules {
		if rule.Name != WarpQUICGuardRuleName {
			continue
		}
		value, fields := routeRuleFromInput(RouteRuleWriteInput{ID: rule.ID, Name: rule.Name, Enabled: true, Priority: priority, Conditions: conditions, OutboundTag: "block"})
		if len(fields) > 0 {
			return nil, &common.ValidationError{Fields: fields}
		}
		value.ID, value.CreatedAt = rule.ID, rule.CreatedAt
		if err := s.store.UpdateRule(ctx, value, rule.Revision); err != nil {
			return nil, err
		}
		updated, err := s.store.GetRule(ctx, rule.ID)
		if err != nil {
			return nil, err
		}
		return &updated, nil
	}
	now := s.now()
	value, fields := routeRuleFromInput(RouteRuleWriteInput{Name: WarpQUICGuardRuleName, Enabled: true, Priority: priority, Conditions: conditions, OutboundTag: "block"})
	if len(fields) > 0 {
		return nil, &common.ValidationError{Fields: fields}
	}
	value.ID, value.Revision, value.CreatedAt, value.UpdatedAt = uuid.NewString(), 1, now, now
	if err := s.store.CreateRule(ctx, value); err != nil {
		return nil, err
	}
	created, err := s.store.GetRule(ctx, value.ID)
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// quicGuardPriority 取所有指向 warp-masque 的启用规则之下最高的空闲优先级：
// QUIC 先被拦、再轮到域名规则把流量交给这条只转发 TCP 的链路，命中即止。
// 已被占用的号码跳过而不是共享——内核对同优先级按行 id 排序，结果不可预期。
// 下方没有空位时（warp 规则排在 0）追加到末尾：仍在 final 之前，而裸 IP 的
// QUIC 本来就命中不了域名规则。
func quicGuardPriority(rules []RouteRule) int {
	minWarp, taken := -1, map[int]bool{}
	for _, rule := range rules {
		if rule.Name == WarpQUICGuardRuleName {
			continue
		}
		taken[rule.Priority] = true
		if routesToWarpMasque(rule) && (minWarp < 0 || rule.Priority < minWarp) {
			minWarp = rule.Priority
		}
	}
	for candidate := minWarp - 1; candidate >= 0; candidate-- {
		if !taken[candidate] {
			return candidate
		}
	}
	priority := 10
	for _, rule := range rules {
		if rule.Priority >= priority {
			priority = rule.Priority + 10
		}
	}
	return priority
}

// ensureRuleSet 按名补建缺失的规则集（种子 ID 约定同 AI 模板）。
func (s *Service) ensureRuleSet(ctx context.Context, tag, rawURL string) error {
	existing, err := s.store.ListRuleSets(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(existing, func(ruleSet RuleSet) bool { return ruleSet.Tag == tag }) {
		return nil
	}
	now := s.now()
	value := RuleSet{ID: fmt.Sprintf("seed-%s", tag), Tag: tag, Format: "binary", URL: rawURL, Revision: 1, CreatedAt: now, UpdatedAt: now}
	return s.store.CreateRuleSet(ctx, value)
}
