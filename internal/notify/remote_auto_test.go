package notify

import (
	"context"
	"testing"
	"time"

	"github.com/haihaipypy/autodocker/internal/hubproto"
	"github.com/haihaipypy/autodocker/internal/model"
)

func autoNodeCandidate() []model.NodeContainer {
	return []model.NodeContainer{
		{
			NodeID: 7, ContainerID: "c1", ContainerName: "web",
			ImageRef: "nginx:1.25", LocalTag: "1.24", LatestTag: "1.25",
			LocalDigest: "sha256:aaa", RemoteDigest: "sha256:bbb",
			Status: model.StatusNewTag, Origin: model.OriginContainer,
		},
	}
}

// 开机延时窗口内不下发：Agent 一连上就上报，不能绕过本机那 10 分钟延时。
func TestAutoUpdateRemoteRespectsStartupDelay(t *testing.T) {
	r := &fakeRemote{online: true}
	s, st := newRemoteService(t, r)
	s.SetStartupAt(func() time.Time { return time.Now().Add(time.Hour) })
	s.AutoUpdateRemote(context.Background(), 7, "node-a", autoNodeCandidate())
	if len(r.calls) != 0 {
		t.Fatalf("开机延时窗口内不该下发更新，实际 %v", r.calls)
	}
	list, err := st.ListNotifications(false, 50)
	if err != nil || len(list) != 0 {
		t.Fatalf("延时窗口内不该落通知，实际 %v / %v", list, err)
	}
}

// 命中自动更新：落一条静默 updating 通知并下发指令；下一轮上报靠 version_key 去重；
// 节点回传 done 后按 daily 策略写进自动更新流水。
func TestAutoUpdateRemoteDispatchAndResult(t *testing.T) {
	r := &fakeRemote{online: true, doneOnDispatch: true}
	s, st := newRemoteService(t, r)
	s.SetAutoNotifyPolicy(func() model.AutoNotifyPolicy { return model.AutoNotifyDaily })
	s.AutoUpdateRemote(context.Background(), 7, "node-a", autoNodeCandidate())
	if len(r.calls) != 1 || r.calls[0] != "c1" {
		t.Fatalf("应下发一次 c1，实际 %v", r.calls)
	}
	if len(r.triggers) != 1 || r.triggers[0] != hubproto.TriggerAuto {
		t.Fatalf("节点自动更新应带 auto 来源，实际 %v", r.triggers)
	}
	list, err := st.ListNotifications(false, 50)
	if err != nil || len(list) != 1 {
		t.Fatalf("应落一条静默记录，实际 %v / %v", list, err)
	}
	n := list[0]
	if n.TriggeredBy != autoRemoteTrigger || n.CardState != model.CardUpdating || !n.Read || n.NodeID != 7 {
		t.Fatalf("静默记录字段不对：%+v", n)
	}
	if len(n.Deliveries) != 0 {
		t.Fatalf("自动更新不该推待确认卡片，实际 %+v", n.Deliveries)
	}

	// 同一版再次上报：去重命中，不再下发。
	s.AutoUpdateRemote(context.Background(), 7, "node-a", autoNodeCandidate())
	if len(r.calls) != 1 {
		t.Fatalf("同一版本不该重复下发，实际 %v", r.calls)
	}

	// 节点回传 done：结果按 daily 策略进流水，不推单独消息。
	s.NodeOpEvent(7, hubproto.Event{
		OpID: "op-1", Phase: hubproto.PhaseDone, ContainerID: "c1", ContainerName: "web",
	})
	events, err := st.ListAutoNotifyEvents(time.Time{})
	if err != nil || len(events) != 1 {
		t.Fatalf("应写入一条自动更新流水，实际 %v / %v", events, err)
	}
	if events[0].Detail != "web：1.24 → 1.25，更新成功" || events[0].NodeName != "node-a" {
		t.Fatalf("流水明细或节点归属不对：%+v", events[0])
	}
	got, err := st.GetNotification(n.ID)
	if err != nil || got.CardState != model.CardDone {
		t.Fatalf("静默记录应翻成完成，实际 %+v / %v", got, err)
	}
}

// 节点正忙（手动或自动更新在跑）时静默跳过，不落记录也不写去重键，
// 等下一轮上报再试。
func TestAutoUpdateRemoteSkipsBusyNode(t *testing.T) {
	r := &fakeRemote{online: true, busy: true}
	s, st := newRemoteService(t, r)
	s.AutoUpdateRemote(context.Background(), 7, "node-a", autoNodeCandidate())
	if len(r.calls) != 0 {
		t.Fatalf("节点忙不该下发，实际 %v", r.calls)
	}
	list, _ := st.ListNotifications(false, 50)
	if len(list) != 0 {
		t.Fatalf("节点忙不该落记录污染去重，实际 %v", list)
	}
}

// 下发失败时把静默记录标失败，且失败始终告警（daily 策略下也不写成功流水）。
func TestAutoUpdateRemoteDispatchFailure(t *testing.T) {
	r := &fakeRemote{online: true, err: context.DeadlineExceeded}
	s, st := newRemoteService(t, r)
	s.SetAutoNotifyPolicy(func() model.AutoNotifyPolicy { return model.AutoNotifyDaily })
	s.AutoUpdateRemote(context.Background(), 7, "node-a", autoNodeCandidate())
	list, err := st.ListNotifications(false, 50)
	if err != nil || len(list) != 1 || list[0].CardState != model.CardFailed {
		t.Fatalf("下发失败应落一条 failed 记录，实际 %v / %v", list, err)
	}
	events, err := st.ListAutoNotifyEvents(time.Time{})
	if err != nil || len(events) != 0 {
		t.Fatalf("失败不该写成功流水，实际 %v / %v", events, err)
	}
}
