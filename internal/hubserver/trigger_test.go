package hubserver

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/haihaipypy/autodocker/internal/hubproto"
	"github.com/haihaipypy/autodocker/internal/store"
)

// 节点事件回传的来源要落进任务记录：自动更新与手动下发不能都叫 hub。
func TestTrackTaskRecordsTrigger(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "trigger.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	s.trackTask(7, "1panel", hubproto.Event{
		Phase: hubproto.PhaseStart, ContainerID: "c1", ContainerName: "web",
		Trigger: hubproto.TriggerAuto,
	}, 0)
	s.trackTask(7, "1panel", hubproto.Event{
		Phase: hubproto.PhaseStart, ContainerID: "c2", ContainerName: "db",
	}, 0)

	list, err := st.ListTasks(10)
	if err != nil || len(list) != 2 {
		t.Fatalf("应有两条远端任务，实际 %+v / %v", list, err)
	}
	byName := map[string]string{}
	for _, task := range list {
		byName[task.ContainerName] = task.TriggeredBy
	}
	if byName["web"] != "hub_auto" || byName["db"] != "hub" {
		t.Fatalf("来源记录不对：%+v", byName)
	}
}

// 老 Agent 不回传 Trigger；Hub 侧下发时记的自动来源要能兜住，
// 且只认领一次，不能把后续同一容器的手动更新也染成自动。
func TestTrackTaskFallsBackToHubAutoSource(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	s.markAutoSource(7, "c3")
	s.trackTask(7, "1panel", hubproto.Event{
		Phase: hubproto.PhaseStart, ContainerID: "c3", ContainerName: "web",
	}, 0)
	s.trackTask(7, "1panel", hubproto.Event{
		Phase: hubproto.PhaseStart, ContainerID: "c3", ContainerName: "web",
	}, 0)

	list, err := st.ListTasks(10)
	if err != nil || len(list) != 2 {
		t.Fatalf("应有两条远端任务，实际 %+v / %v", list, err)
	}
	// 列表最新在前：第一条是后来的手动更新，第二条是那次自动更新。
	if list[0].TriggeredBy != "hub" || list[1].TriggeredBy != "hub_auto" {
		t.Fatalf("老 Agent 兜底来源不对：%+v / %+v", list[0], list[1])
	}
}
