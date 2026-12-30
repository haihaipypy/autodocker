package store

import (
	"testing"
	"time"

	"github.com/haihaipypy/autodocker/internal/model"
)

// 老库的节点自动更新与手动下发都记成 hub，回填必须把自动那条认回来，
// 且不能把真正的手动更新误标成自动。
func TestBackfillAutoTaskTriggers(t *testing.T) {
	s := newTargetStore(t)
	now := time.Now().Unix()

	insertTask := func(name, nodeName, trigger string, createdAt, finishedAt int64) int64 {
		t.Helper()
		id, err := s.CreateTask(&model.Task{
			ContainerName: name,
			NodeName:      nodeName,
			TriggeredBy:   trigger,
			CreatedAt:     time.Unix(createdAt, 0),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.db.Exec(`UPDATE tasks SET status = ?, finished_at = ? WHERE id = ?`,
			string(model.TaskSuccess), finishedAt, id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}

	// 1. 静默通知对齐：节点自动更新。
	autoID := insertTask("freellmapi-freellmapi-1", "node-a", "hub", now-300, now-280)
	if _, err := s.db.Exec(
		`INSERT INTO notifications(image_ref, kind, container_name, node_name, triggered_by, read, created_at)
		 VALUES('ghcr.io/x/y:latest', 'new_version', ?, ?, 'auto', 1, ?)`,
		"freellmapi-freellmapi-1", "node-a", now-301,
	); err != nil {
		t.Fatal(err)
	}

	// 2. 老流水对齐：2.4.8 之前节点名拼在 detail 里，node_name 列为空。
	legacyID := insertTask("freellmapi-freellmapi-1", "node-a", "hub", now-900, now-880)
	if err := s.AddAutoNotifyEvent(time.Unix(now-879, 0),
		"node-a · freellmapi-freellmapi-1：3.1 → 3.2，更新成功", ""); err != nil {
		t.Fatal(err)
	}

	// 3. 手动下发：没有静默通知、没有流水，必须保持 hub。
	manualID := insertTask("freellmapi-freellmapi-1", "node-a", "hub", now-600, now-570)

	// 4. 同名容器、不同节点且时刻接近：不能串台。
	otherNodeID := insertTask("freellmapi-freellmapi-1", "node-b", "hub", now-302, now-279)

	// 5. 已经是 hub_auto 的新记录：不动。
	newAutoID := insertTask("freellmapi-freellmapi-1", "node-a", "hub_auto", now-100, now-80)

	n, err := s.BackfillAutoTaskTriggers()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应回填 2 条（静默通知 + 老流水），实际 %d", n)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{autoID, "hub_auto"},
		{legacyID, "hub_auto"},
		{manualID, "hub"},
		{otherNodeID, "hub"},
		{newAutoID, "hub_auto"},
	} {
		got, err := s.GetTask(tc.id)
		if err != nil {
			t.Fatal(err)
		}
		if got.TriggeredBy != tc.want {
			t.Errorf("任务 %d 来源应为 %q，实际 %q", tc.id, tc.want, got.TriggeredBy)
		}
	}

	// 幂等：再跑一次不应再改任何行。
	if n, err := s.BackfillAutoTaskTriggers(); err != nil || n != 0 {
		t.Fatalf("回填应幂等，实际 n=%d err=%v", n, err)
	}
}
