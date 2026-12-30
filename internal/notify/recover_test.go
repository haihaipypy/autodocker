package notify

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/store"
)

// makeLocalUpdatingNotification 造一条卡在「更新中」的本地通知（node_id=0）。
// 这正是进程被强杀、runUpdate 收尾没执行后留在库里的样子。
func makeLocalUpdatingNotification(t *testing.T, st *store.Store, containerID string) *model.Notification {
	t.Helper()
	n := &model.Notification{
		ImageRef: "nginx:latest", ContainerID: containerID, ContainerName: "web-" + containerID,
		NodeID: 0, VersionKey: "digest:sha256:aaa",
		Kind: model.NotifNewVersion, Title: "web 有新版本可用",
		CardState: model.CardUpdating,
	}
	id, err := st.CreateNotification(n)
	if err != nil {
		t.Fatalf("写入通知失败: %v", err)
	}
	n.ID = id
	return n
}

// 核心回归：本地僵尸更新卡片在启动恢复后必须变成带「重试更新」按钮的失败态。
// 之前没有这一步，网页显示「已失败」而卡片永远停在「更新中」，用户点不了只能开网页。
func TestRecoverInterruptedUpdatesMarksLocalCardFailed(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "n.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Service{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), baseCtx: context.Background()}

	n := makeLocalUpdatingNotification(t, st, "c1")

	if got := s.RecoverInterruptedUpdates(); got != 1 {
		t.Fatalf("应收尾 1 条中断卡片，实际 %d", got)
	}
	after, err := st.GetNotification(n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CardState != model.CardFailed {
		t.Errorf("恢复后卡片应为 failed，实际 %q", after.CardState)
	}
	if after.CardDetail == "" {
		t.Error("失败态必须带上说明，否则用户不知道发生了什么、该怎么重试")
	}
	// 重复调用不应把别的卡片也算进去，也不应改坏已恢复的。
	if got := s.RecoverInterruptedUpdates(); got != 0 {
		t.Errorf("已恢复的卡片不该再被收尾，实际 %d", got)
	}
}

// 远端通知不能碰：进程重启时 Agent 可能还在跑，结果由节点 done 事件收尾。
// 这里误标失败，会让一次本该成功的更新被误报，且 done 事件按 updating 已找不到通知。
func TestRecoverInterruptedUpdatesSkipsRemote(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "n.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Service{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), baseCtx: context.Background()}

	n := createRemoteNotification(t, st, 7) // card_state = updating, node_id = 7

	if got := s.RecoverInterruptedUpdates(); got != 0 {
		t.Fatalf("远端通知不该被收尾，实际 %d", got)
	}
	after, _ := st.GetNotification(n.ID)
	if after.CardState != model.CardUpdating {
		t.Errorf("远端卡片应保持 updating 等 done 事件，实际 %q", after.CardState)
	}
}

// 真的还有本地任务在跑时不能收尾 —— 双保险，避免把进行中的更新误报成失败。
func TestRecoverInterruptedUpdatesSkipsRunningTask(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "n.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Service{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), baseCtx: context.Background()}

	n := makeLocalUpdatingNotification(t, st, "c1")
	if _, err := st.CreateTask(&model.Task{
		NotificationID: n.ID, ImageRef: n.ImageRef, ContainerID: n.ContainerID,
		ContainerName: n.ContainerName, Status: model.TaskRunning,
	}); err != nil {
		t.Fatal(err)
	}

	if got := s.RecoverInterruptedUpdates(); got != 0 {
		t.Fatalf("仍在运行的任务不该被收尾，实际 %d", got)
	}
	after, _ := st.GetNotification(n.ID)
	if after.CardState != model.CardUpdating {
		t.Errorf("运行中的卡片应保持 updating，实际 %q", after.CardState)
	}
}
