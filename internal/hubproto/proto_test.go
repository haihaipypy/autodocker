package hubproto

import "testing"

// 节点自动更新与手动下发在更新历史里必须分开，不能用同一个 hub。
func TestHubTaskTrigger(t *testing.T) {
	if got := HubTaskTrigger(TriggerAuto); got != "hub_auto" {
		t.Errorf("自动更新应标成 hub_auto，实际 %q", got)
	}
	for _, in := range []string{"", "manual", "unknown"} {
		if got := HubTaskTrigger(in); got != "hub" {
			t.Errorf("HubTaskTrigger(%q) = %q，期望 hub", in, got)
		}
	}
}
