package singlevps

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	serviceprotocol "github.com/keepon-online/sb-ops/internal/service/protocol"
)

// portHopRulePrefix tags the iptables rules this service manages in the nat
// table's PREROUTING chain.
const portHopRulePrefix = "sb-port-hop-"

// desiredPortHopRules lists the port-hop rules the enabled Hysteria2/TUIC
// protocols declare: one per protocol with a configured range, mapping that UDP
// range onto the protocol's real listen port so clients can hop across it.
func desiredPortHopRules(protocols []serviceprotocol.Protocol) []portHopRuleSpec {
	desired := []portHopRuleSpec{}
	for _, protocol := range protocols {
		if !protocol.Enabled || (protocol.Type != serviceprotocol.TypeHysteria2 && protocol.Type != serviceprotocol.TypeTUIC) {
			continue
		}
		from, to := settingInt(protocol, "portHopFrom"), settingInt(protocol, "portHopTo")
		if from <= 0 && to <= 0 {
			continue
		}
		desired = append(desired, portHopRuleSpec{ID: protocol.ID, ListenPort: protocol.ListenPort, From: from, To: to})
	}
	return desired
}

// portHopCommands is how the port-hop reconcile talks to iptables. Tests
// substitute a fake nat table.
type portHopCommands struct {
	snapshot func(ctx context.Context) (string, error)
	run      func(ctx context.Context, args ...string) error
}

// reconcilePortHop converges the managed REDIRECT rules in the nat table's
// PREROUTING chain to what the enabled Hysteria2/TUIC protocols declare: rules
// that already match are left alone, changed or unknown managed rules are
// removed, missing ones added. Rules are tagged with a "sb-port-hop-<id>"
// comment so only rules this service manages are touched. It is best-effort:
// an iptables failure is returned for the caller to log without failing the
// sync, and a rule that cannot be removed does not stop the rest.
func reconcilePortHop(ctx context.Context, protocols []serviceprotocol.Protocol) error {
	return reconcilePortHopWith(ctx, protocols, portHopCommands{
		snapshot: defaultPortHopSnapshot,
		run: func(ctx context.Context, args ...string) error {
			if _, err := exec.CommandContext(ctx, "iptables", args...).Output(); err != nil {
				var exitErr *exec.ExitError
				if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
					// iptables 只在 stderr 里说明原因，带上它才知道命令错在哪。
					return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
				}
				return err
			}
			return nil
		},
	})
}

func reconcilePortHopWith(ctx context.Context, protocols []serviceprotocol.Protocol, commands portHopCommands) error {
	desired := desiredPortHopRules(protocols)
	output, err := commands.snapshot(ctx)
	if err != nil {
		// 没有跳跃协议时没有要对账的东西：读不到 iptables（非 root、无
		// netfilter、未安装）按无事处理，免得空闲面板刷日志。
		if len(desired) == 0 {
			return nil
		}
		return fmt.Errorf("读取 iptables 规则失败: %w", err)
	}
	want := make(map[string]portHopRuleSpec, len(desired))
	for _, rule := range desired {
		want[rule.ID] = rule
	}
	var errs []error
	present := map[string]bool{}
	for line := range strings.SplitSeq(output, "\n") {
		// "-S" 的行是 "-A PREROUTING <规则>": 只有链名之后的部分才是规则，
		// 交给 "-D PREROUTING" 的必须是它——把链名一起带上，iptables 会把它
		// 当成规则号而报错。
		spec, managed := managedPortHopRule(line)
		if !managed {
			continue
		}
		if current, ok := parsePortHopRule(line); ok {
			if wanted, found := want[current.ID]; found && wanted == current {
				present[current.ID] = true
				continue
			}
		}
		if err := commands.run(ctx, append([]string{"-t", "nat", "-D", "PREROUTING"}, spec...)...); err != nil {
			errs = append(errs, fmt.Errorf("移除旧端口跳跃规则失败: %w", err))
		}
	}
	for _, rule := range desired {
		if present[rule.ID] {
			continue
		}
		args := []string{"-t", "nat", "-A", "PREROUTING", "-p", "udp",
			"--dport", fmt.Sprintf("%d:%d", rule.From, rule.To),
			"-m", "comment", "--comment", portHopRulePrefix + rule.ID,
			"-j", "REDIRECT", "--to-ports", strconv.Itoa(rule.ListenPort)}
		if err := commands.run(ctx, args...); err != nil {
			errs = append(errs, fmt.Errorf("添加端口跳跃规则失败: %w", err))
		}
	}
	return errors.Join(errs...)
}

// managedPortHopRule reports whether one "iptables -t nat -S PREROUTING" line
// is a rule this service manages and, if so, returns the rule spec that follows
// the chain name.
func managedPortHopRule(line string) ([]string, bool) {
	if !strings.Contains(line, portHopRulePrefix) {
		return nil, false
	}
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[0] != "-A" || fields[1] != "PREROUTING" {
		return nil, false
	}
	return fields[2:], true
}

func settingInt(protocol serviceprotocol.Protocol, key string) int {
	switch value := protocol.Settings[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	default:
		return 0
	}
}
