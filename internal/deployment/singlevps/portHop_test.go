package singlevps

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	serviceprotocol "github.com/keepon-online/sb-ops/internal/service/protocol"
)

// fakePortHopNAT emulates the nat table's PREROUTING chain closely enough that
// a malformed command fails the way real iptables does. rules holds lines the
// way "iptables -t nat -S PREROUTING" prints them.
type fakePortHopNAT struct {
	rules      []string
	calls      []string // every mutation, joined for assertions
	readErr    error
	failDelete bool
}

func (f *fakePortHopNAT) commands() portHopCommands {
	return portHopCommands{snapshot: f.snapshot, run: f.run}
}

func (f *fakePortHopNAT) snapshot(context.Context) (string, error) {
	if f.readErr != nil {
		return "", f.readErr
	}
	return strings.Join(append([]string{"-P PREROUTING ACCEPT"}, f.rules...), "\n") + "\n", nil
}

func (f *fakePortHopNAT) run(_ context.Context, args ...string) error {
	f.calls = append(f.calls, strings.Join(args, " "))
	if len(args) < 5 || args[0] != "-t" || args[1] != "nat" || args[3] != "PREROUTING" ||
		(args[2] != "-A" && args[2] != "-D") {
		return errors.New("exit status 3: unrecognized command in fake iptables")
	}
	spec := args[4:]
	// iptables 把紧跟链名的裸词当成规则号。
	if len(spec) == 0 || !strings.HasPrefix(spec[0], "-") {
		return fmt.Errorf("exit status 2: Invalid rule number `%s'", spec[0])
	}
	if args[2] == "-A" {
		f.rules = append(f.rules, "-A PREROUTING "+strings.Join(withImplicitUDPMatch(spec), " "))
		return nil
	}
	if f.failDelete {
		return errors.New("exit status 1: Rule does not exist")
	}
	for i, rule := range f.rules {
		if slices.Equal(explicitOnly(strings.Fields(rule)[2:]), explicitOnly(spec)) {
			f.rules = append(f.rules[:i], f.rules[i+1:]...)
			return nil
		}
	}
	return errors.New("exit status 1: Rule does not exist")
}

// withImplicitUDPMatch prints a rule spec the way "-S" does: the udp match that
// "-p udp" implies is spelled out.
func withImplicitUDPMatch(spec []string) []string {
	printed := []string{}
	for i := 0; i < len(spec); i++ {
		printed = append(printed, spec[i])
		if spec[i] == "-p" && i+1 < len(spec) && spec[i+1] == "udp" {
			printed = append(printed, spec[i+1], "-m", "udp")
			i++
		}
	}
	return printed
}

// explicitOnly drops the implied "-m udp" so two spellings of one rule compare
// equal.
func explicitOnly(spec []string) []string {
	kept := []string{}
	for i := 0; i < len(spec); i++ {
		if spec[i] == "-m" && i+1 < len(spec) && spec[i+1] == "udp" {
			i++
			continue
		}
		kept = append(kept, spec[i])
	}
	return kept
}

func hopProtocol(id string, listenPort, from, to int) serviceprotocol.Protocol {
	return serviceprotocol.Protocol{
		ID: id, Enabled: true, Type: serviceprotocol.TypeHysteria2, ListenPort: listenPort,
		Settings: map[string]any{"portHopFrom": from, "portHopTo": to},
	}
}

// 两台跳跃协议各一条规则：生产里的形态（同一段范围、不同监听端口）。
const (
	ruleP1 = "-A PREROUTING -p udp -m udp --dport 20000:30000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003"
	ruleP2 = "-A PREROUTING -p udp -m udp --dport 20000:30000 -m comment --comment sb-port-hop-p2 -j REDIRECT --to-ports 10004"

	addP1 = "-t nat -A PREROUTING -p udp --dport 20000:30000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003"
	addP2 = "-t nat -A PREROUTING -p udp --dport 20000:30000 -m comment --comment sb-port-hop-p2 -j REDIRECT --to-ports 10004"
	delP1 = "-t nat -D PREROUTING -p udp -m udp --dport 20000:30000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003"
)

func TestReconcilePortHopAddsRulesForEmptyChain(t *testing.T) {
	nat := &fakePortHopNAT{}
	err := reconcilePortHopWith(context.Background(), []serviceprotocol.Protocol{
		hopProtocol("p1", 10003, 20000, 30000), hopProtocol("p2", 10004, 20000, 30000),
	}, nat.commands())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !slices.Equal(nat.calls, []string{addP1, addP2}) {
		t.Fatalf("写入命令 = %q", nat.calls)
	}
	if !slices.Equal(nat.rules, []string{ruleP1, ruleP2}) {
		t.Fatalf("规则 = %q", nat.rules)
	}
}

// TestReconcilePortHopReplacesChangedRule 是回归用例：规则变了要删旧加新。
// "-S" 的行去掉 -A 之后仍带着链名，删除命令若把链名一起带上，iptables 把它
// 当成规则号而失败（自项目初始提交、v0.2.0 起的缺陷：每轮对账都卡在删除，
// 新规则从未加上）。
func TestReconcilePortHopReplacesChangedRule(t *testing.T) {
	cases := []struct {
		name     string
		protocol serviceprotocol.Protocol
		add      string
		added    string
	}{
		{"跳跃范围变了", hopProtocol("p1", 10003, 31000, 32000),
			"-t nat -A PREROUTING -p udp --dport 31000:32000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003",
			"-A PREROUTING -p udp -m udp --dport 31000:32000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003"},
		{"监听端口变了", hopProtocol("p1", 10013, 20000, 30000),
			"-t nat -A PREROUTING -p udp --dport 20000:30000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10013",
			"-A PREROUTING -p udp -m udp --dport 20000:30000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10013"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			nat := &fakePortHopNAT{rules: []string{ruleP1, ruleP2}}
			err := reconcilePortHopWith(context.Background(),
				[]serviceprotocol.Protocol{testCase.protocol, hopProtocol("p2", 10004, 20000, 30000)}, nat.commands())
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			// 只动变了的那条：p2 没变，不该被删了重加。
			if !slices.Equal(nat.calls, []string{delP1, testCase.add}) {
				t.Fatalf("写入命令 = %q", nat.calls)
			}
			if !slices.Equal(nat.rules, []string{ruleP2, testCase.added}) {
				t.Fatalf("规则 = %q", nat.rules)
			}
		})
	}
}

func TestReconcilePortHopLeavesMatchingRulesAlone(t *testing.T) {
	// 第二条按旧版添加命令的选项顺序写（注释在末尾），解析不应依赖顺序。
	nat := &fakePortHopNAT{rules: []string{ruleP1,
		"-A PREROUTING -p udp -m udp --dport 20000:30000 -j REDIRECT --to-ports 10004 -m comment --comment sb-port-hop-p2"}}
	err := reconcilePortHopWith(context.Background(),
		[]serviceprotocol.Protocol{hopProtocol("p1", 10003, 20000, 30000), hopProtocol("p2", 10004, 20000, 30000)}, nat.commands())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(nat.calls) != 0 {
		t.Fatalf("规则没变却写了 iptables: %q", nat.calls)
	}
	if len(nat.rules) != 2 {
		t.Fatalf("规则 = %q", nat.rules)
	}
}

func TestReconcilePortHopRemovesRulesNoLongerDesired(t *testing.T) {
	nat := &fakePortHopNAT{rules: []string{ruleP1}}
	// 关闭跳跃、协议停用、非 UDP 协议带着跳跃设置：都不该再有规则。
	disabled := hopProtocol("p3", 10005, 20000, 30000)
	disabled.Enabled = false
	tcp := hopProtocol("p4", 10443, 20000, 30000)
	tcp.Type = serviceprotocol.TypeVLESS
	err := reconcilePortHopWith(context.Background(),
		[]serviceprotocol.Protocol{hopProtocol("p1", 10003, 0, 0), disabled, tcp}, nat.commands())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !slices.Equal(nat.calls, []string{delP1}) {
		t.Fatalf("写入命令 = %q", nat.calls)
	}
	if len(nat.rules) != 0 {
		t.Fatalf("规则 = %q", nat.rules)
	}
}

func TestReconcilePortHopLeavesForeignRulesAlone(t *testing.T) {
	foreign := []string{"-A PREROUTING -m addrtype --dst-type LOCAL -j DOCKER", "-A PREROUTING -j ACCEPT"}
	nat := &fakePortHopNAT{rules: slices.Clone(foreign)}
	err := reconcilePortHopWith(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 20000, 30000)}, nat.commands())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !slices.Equal(nat.calls, []string{addP1}) {
		t.Fatalf("写入命令 = %q", nat.calls)
	}
	if !slices.Equal(nat.rules, append(slices.Clone(foreign), ruleP1)) {
		t.Fatalf("规则 = %q", nat.rules)
	}
}

func TestReconcilePortHopRemovalFailureDoesNotBlockAdds(t *testing.T) {
	nat := &fakePortHopNAT{rules: []string{ruleP1}, failDelete: true}
	err := reconcilePortHopWith(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 31000, 32000)}, nat.commands())
	if err == nil || !strings.Contains(err.Error(), "移除旧端口跳跃规则失败") {
		t.Fatalf("err = %v，应带着删除失败的原因", err)
	}
	added := "-t nat -A PREROUTING -p udp --dport 31000:32000 -m comment --comment sb-port-hop-p1 -j REDIRECT --to-ports 10003"
	if !slices.Equal(nat.calls, []string{delP1, added}) {
		t.Fatalf("删除失败后仍应继续添加: %q", nat.calls)
	}
}

func TestReconcilePortHopToleratesUnreadableTableWhenIdle(t *testing.T) {
	nat := &fakePortHopNAT{readErr: errors.New("permission denied")}
	if err := reconcilePortHopWith(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 0, 0)}, nat.commands()); err != nil {
		t.Fatalf("没有跳跃协议时读不到 iptables 应按无事处理，err = %v", err)
	}
	if len(nat.calls) != 0 {
		t.Fatalf("写入命令 = %q", nat.calls)
	}
	err := reconcilePortHopWith(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 20000, 30000)}, nat.commands())
	if err == nil || !strings.Contains(err.Error(), "读取 iptables 规则失败") {
		t.Fatalf("err = %v，有跳跃协议时读不到 iptables 应报错", err)
	}
}

func TestReconcilePortHopNeedsIPtablesOnlyWhenHopping(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // 没有 iptables
	if err := reconcilePortHop(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 0, 0)}); err != nil {
		t.Fatalf("没有跳跃协议时缺 iptables 应按无事处理，err = %v", err)
	}
	err := reconcilePortHop(context.Background(), []serviceprotocol.Protocol{hopProtocol("p1", 10003, 20000, 30000)})
	if err == nil || !strings.Contains(err.Error(), "未找到 iptables") {
		t.Fatalf("err = %v，应报告缺少 iptables", err)
	}
}
