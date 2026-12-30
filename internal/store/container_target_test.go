package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func newTargetStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "targets.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// 容器目标是按精确名字存的：设了 foo 不能顺手把 foobar 也变成自动。
func TestContainerTargetsExactAndReplace(t *testing.T) {
	s := newTargetStore(t)
	if err := s.SetContainerTarget("foo", "auto"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.GetContainerTarget("foo")
	if err != nil || !ok || got.Mode != "auto" {
		t.Fatalf("foo 应为 auto，实际 %+v / %v / %v", got, ok, err)
	}
	if _, ok, err := s.GetContainerTarget("foobar"); err != nil || ok {
		t.Fatalf("精确匹配不该命中 foobar，实际 %v / %v", ok, err)
	}
	if err := s.SetContainerTarget("bar", "auto"); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListContainerTargets()
	if err != nil || len(list) != 2 {
		t.Fatalf("应有两条目标，实际 %v / %v", list, err)
	}
	// 整体替换：丢掉的 foo 必须真的没了，不能留着旧的自动更新目标。
	if err := s.ReplaceContainerTargets([]ContainerTarget{{Name: "bar", Mode: "notify"}}); err != nil {
		t.Fatal(err)
	}
	list, _ = s.ListContainerTargets()
	if len(list) != 1 || list[0].Name != "bar" || list[0].Mode != "notify" {
		t.Fatalf("替换后应只剩 bar/notify，实际 %v", list)
	}
}

// 非法模式必须挡住，否则页面传个拼错的值就把容器静默变成未知状态。
func TestContainerTargetRejectsInvalidMode(t *testing.T) {
	s := newTargetStore(t)
	if err := s.SetContainerTarget("foo", "AUTO"); err == nil {
		t.Fatal("大写 AUTO 不该被接受")
	}
}

// 汇总按「上次通知到现在」取窗口：起点之前的不该再出现，窗口内的按写入顺序返回。
// 关键场景是跨天 —— 按自然日聚合会把「昨天汇总后、今天零点前」的更新丢掉，
// 这里那条 12-09 23:50 的流水就是专门钉这个的。
func TestAutoNotifyEventWindow(t *testing.T) {
	s := newTargetStore(t)
	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.Local)
	since := now.AddDate(0, 0, -1) // 上次通知：昨天 16:00
	for _, e := range []struct {
		at       time.Time
		detail   string
		nodeName string
	}{
		{time.Date(2026, 12, 9, 10, 0, 0, 0, time.Local), "窗口前的更早一条", ""},
		{time.Date(2026, 12, 9, 15, 59, 0, 0, time.Local), "窗口前最后一条", ""},
		{time.Date(2026, 12, 9, 23, 50, 0, 0, time.Local), "跨天那条", "node-a"},
		{time.Date(2026, 12, 10, 9, 0, 0, 0, time.Local), "今天那条", ""},
	} {
		if err := s.AddAutoNotifyEvent(e.at, e.detail, e.nodeName); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.ListAutoNotifyEvents(since)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("窗口内应有 2 条（含跨天那条），实际 %d 条: %+v", len(got), got)
	}
	if got[0].Detail != "跨天那条" || got[1].Detail != "今天那条" {
		t.Fatalf("跨天的流水必须被收进来，实际 %+v", got)
	}
	if got[0].NodeName != "node-a" || got[1].NodeName != "" {
		t.Fatalf("节点归属应能读回，实际 %+v", got)
	}
	if !got[0].At.Equal(time.Date(2026, 12, 9, 23, 50, 0, 0, time.Local)) {
		t.Fatalf("时刻回落有偏差，实际 %v", got[0].At)
	}

	// 写入时顺手清掉 30 天前的流水，避免表无限增长。
	if err := s.AddAutoNotifyEvent(now.AddDate(0, 0, -40), "远古那条", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAutoNotifyEvent(now.Add(time.Hour), "刚写入", ""); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListAutoNotifyEvents(now.AddDate(0, 0, -365))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		if e.Detail == "远古那条" {
			t.Fatal("40 天前的流水应已被清理")
		}
	}
}

// 与 1.10.0 / 2.1.0 同一个坑：CREATE TABLE IF NOT EXISTS 不给老库补列。
// auto_notify_days 是 2.3.x 早期才有的表，之前装过的库缺 receipt 列。
// 表已被流水表取代，但补列仍要能跑通，否则老库升级时 Open 会直接失败。
func TestAutoNotifyReceiptColumnBackfilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE auto_notify_days (
			day TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 0,
			detail TEXT NOT NULL DEFAULT '', notified INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO auto_notify_days(day, count, detail, notified) VALUES('2026-12-09', 1, 'web 更新成功', 0)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{db: db}
	if err := s.addAutoNotifyDayColumns(); err != nil {
		t.Fatalf("补列失败: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT count FROM auto_notify_days WHERE day = '2026-12-09'`).Scan(&count); err != nil {
		t.Fatalf("老数据应保留可读: %v", err)
	}
	if count != 1 {
		t.Fatalf("老行应保留，实际 count=%d", count)
	}
}

// 2.5.0 给 auto_notify_events 加了 node_name，老库必须 ALTER 补上，
// 否则打开老库后日报读流水直接报 no such column。
func TestAutoNotifyEventNodeColumnBackfilled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old-events.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE auto_notify_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL DEFAULT 0,
			detail TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO auto_notify_events(at, detail) VALUES(1765356000000, 'web：1.0 → 1.1，更新成功')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{db: db}
	if err := s.addAutoNotifyEventColumns(); err != nil {
		t.Fatalf("补列失败: %v", err)
	}
	events, err := s.ListAutoNotifyEvents(time.Time{})
	if err != nil || len(events) != 1 {
		t.Fatalf("老流水应保留可读，实际 %+v / %v", events, err)
	}
	if events[0].NodeName != "" {
		t.Fatalf("老流水应归到 Hub（空节点名），实际 %q", events[0].NodeName)
	}
}

// 用户设完自动更新会重启应用、升级版本。目标表必须真正落盘：
// 只活在内存里的话，重启后页面还显示自动、巡检却全按手动走，最难查。
func TestContainerTargetsSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.SetContainerTarget("web", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := s1.SetContainerTarget("db", "notify"); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })

	web, ok, err := s2.GetContainerTarget("web")
	if err != nil || !ok || web.Mode != "auto" {
		t.Fatalf("重启后 web 应仍是 auto，实际 %+v / %v / %v", web, ok, err)
	}
	db, ok, err := s2.GetContainerTarget("db")
	if err != nil || !ok || db.Mode != "notify" {
		t.Fatalf("重启后 db 应仍是 notify，实际 %+v / %v / %v", db, ok, err)
	}
	// 自动更新跑起来还得靠 ListContainerTargets，这条路径也要验。
	list, err := s2.ListContainerTargets()
	if err != nil || len(list) != 2 {
		t.Fatalf("重启后目标列表应有 2 条，实际 %v / %v", list, err)
	}
}

// 节点维度：本机与节点、不同节点之间的同名容器各管各的。
func TestContainerTargetsPerNode(t *testing.T) {
	s := newTargetStore(t)
	if err := s.SetContainerTargetForNode(0, "web", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerTargetForNode(3, "web", "notify"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerTargetForNode(5, "web", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerTargetForNode(5, "db", "auto"); err != nil {
		t.Fatal(err)
	}
	local, ok, err := s.GetContainerTarget("web")
	if err != nil || !ok || local.Mode != "auto" {
		t.Fatalf("本机 web 应为 auto，实际 %+v / %v / %v", local, ok, err)
	}
	n3, ok, err := s.GetContainerTargetForNode(3, "web")
	if err != nil || !ok || n3.Mode != "notify" {
		t.Fatalf("节点 3 的 web 应为 notify，实际 %+v / %v / %v", n3, ok, err)
	}
	auto3, err := s.ListAutoContainerTargets(3)
	if err != nil || len(auto3) != 0 {
		t.Fatalf("节点 3 不该有自动更新目标，实际 %v / %v", auto3, err)
	}
	auto5, err := s.ListAutoContainerTargets(5)
	if err != nil || !auto5["web"] || !auto5["db"] {
		t.Fatalf("节点 5 应有两个自动更新目标，实际 %v / %v", auto5, err)
	}
	// 设置页保存本机目标绝不能把节点目标一起清掉。
	if err := s.ReplaceContainerTargets([]ContainerTarget{{Name: "web", Mode: "notify"}}); err != nil {
		t.Fatal(err)
	}
	auto5, _ = s.ListAutoContainerTargets(5)
	if len(auto5) != 2 {
		t.Fatalf("替换本机目标后节点 5 的目标不该被清掉，实际 %v", auto5)
	}
	// 删节点时清掉它名下的目标，不碰其它节点。
	if err := s.DeleteContainerTargetsForNode(5); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerTargetForNode(3, "web", "auto"); err != nil {
		t.Fatal(err)
	}
	auto3, _ = s.ListAutoContainerTargets(3)
	if !auto3["web"] {
		t.Fatalf("节点 3 的目标不该被误删，实际 %v", auto3)
	}
}

// 老库迁移：从「name 单主键」升到「(node_id, name) 复合主键」，
// 原有的本机目标必须原样保留，且升级后可以给节点设同名目标。
func TestContainerTargetsMigrateFromLegacySchema(t *testing.T) {
	p := filepath.Join(t.TempDir(), "legacy.db")
	old, err := sql.Open("sqlite", "file:"+p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE container_targets (
		name TEXT PRIMARY KEY, mode TEXT NOT NULL DEFAULT 'notify', updated_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO container_targets(name, mode, updated_at) VALUES('web', 'auto', ?)`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()

	s, err := Open(p)
	if err != nil {
		t.Fatalf("老库迁移失败: %v", err)
	}
	defer s.Close()
	web, ok, err := s.GetContainerTarget("web")
	if err != nil || !ok || web.Mode != "auto" {
		t.Fatalf("迁移后本机 web 应保留 auto，实际 %+v / %v / %v", web, ok, err)
	}
	if err := s.SetContainerTargetForNode(9, "web", "notify"); err != nil {
		t.Fatalf("迁移后应能给节点设同名目标: %v", err)
	}
	// 再打开一次验证幂等，不会重复重建报错。
	s2, err := Open(p)
	if err != nil {
		t.Fatalf("重复迁移失败: %v", err)
	}
	_ = s2.Close()
}
