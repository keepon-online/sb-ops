package compiler

import (
	"testing"

	servicesingbox "github.com/keepon-online/sb-ops/internal/service/singbox"
)

// 仅拦 UDP 的 block 规则编译为静默的规则动作 reject(drop)：内核的遗留
// block 出站对每条 UDP 流打 INFO 并以 EPERM 失败、入站再记一条 ERROR；含
// TCP 的拦截与其它出站保持原样。
func TestSingBoxRouteUDPOnlyBlockCompilesToSilentReject(t *testing.T) {
	rules := []servicesingbox.RouteRule{
		{ID: "quic", Name: "WARP QUIC 拒绝", Enabled: true, Priority: 5, OutboundTag: "block",
			Conditions: servicesingbox.RouteConditions{RuleSets: []string{"google-ip"}, Networks: []string{"udp"}, Ports: []int{443}}},
		{ID: "private", Name: "拒绝私网与回环", Enabled: true, Priority: 0, OutboundTag: "block",
			Conditions: servicesingbox.RouteConditions{IPCIDRs: []string{"10.0.0.0/8"}}},
		{ID: "both", Name: "tcp 与 udp 都拦", Enabled: true, Priority: 8, OutboundTag: "block",
			Conditions: servicesingbox.RouteConditions{Networks: []string{"tcp", "udp"}}},
		{ID: "routed", Name: "udp 放行", Enabled: true, Priority: 20, OutboundTag: "proxy",
			Conditions: servicesingbox.RouteConditions{Networks: []string{"udp"}}},
	}
	route := singBoxRoute(servicesingbox.Config{}, rules, nil, "")
	compiled := route["rules"].([]any)
	if len(compiled) != len(rules) {
		t.Fatalf("rules = %d, want %d", len(compiled), len(rules))
	}
	quic := compiled[0].(map[string]any)
	if quic["action"] != "reject" || quic["method"] != "drop" {
		t.Fatalf("UDP-only block rule = %#v, want action reject/drop", quic)
	}
	if _, ok := quic["outbound"]; ok {
		t.Fatalf("规则动作形态不应再写 outbound: %#v", quic)
	}
	if quic["network"].([]string)[0] != "udp" || quic["port"].([]int)[0] != 443 || quic["rule_set"].([]string)[0] != "google-ip" {
		t.Fatalf("条件字段丢失: %#v", quic)
	}
	for index, want := range []string{"block", "block", "proxy"} {
		rule := compiled[index+1].(map[string]any)
		if rule["outbound"] != want {
			t.Fatalf("rule[%d] = %#v, want outbound %q", index+1, rule, want)
		}
		if _, ok := rule["action"]; ok {
			t.Fatalf("rule[%d] 不应改写成规则动作: %#v", index+1, rule)
		}
	}
}

func TestUDPOnly(t *testing.T) {
	for _, tc := range []struct {
		networks []string
		want     bool
	}{
		{nil, false},
		{[]string{"udp"}, true},
		{[]string{"udp", "udp"}, true},
		{[]string{"tcp"}, false},
		{[]string{"tcp", "udp"}, false},
	} {
		if got := udpOnly(tc.networks); got != tc.want {
			t.Fatalf("udpOnly(%v) = %v, want %v", tc.networks, got, tc.want)
		}
	}
}
