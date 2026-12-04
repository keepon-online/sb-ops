package app

import (
	"testing"

	controlwarphealth "github.com/keepon-online/sb-ops/internal/warphealth"
)

func TestWarpHealthReportable(t *testing.T) {
	// 启动后首轮探测之前：既无判定也无失败窗口——不上报，未部署实例静默。
	if warpHealthReportable(controlwarphealth.Snapshot{}) {
		t.Fatal("空快照不应上报")
	}
	// QUIC 绕过是配置级结论，不依赖链路判定也要上报（首轮探测之前就成立）。
	if !warpHealthReportable(controlwarphealth.Snapshot{QUICBypass: "QUIC 会绕过 WARP 直连"}) {
		t.Fatal("仅凭 QUIC 绕过也应上报")
	}
	// 有成功判定、或间歇失败已构成窗口，照常上报。
	if !warpHealthReportable(controlwarphealth.Snapshot{Verdict: controlwarphealth.VerdictOK}) {
		t.Fatal("有链路判定应上报")
	}
	if !warpHealthReportable(controlwarphealth.Snapshot{RecentFails: controlwarphealth.RecentFailThreshold}) {
		t.Fatal("间歇失败达标应上报")
	}
}
