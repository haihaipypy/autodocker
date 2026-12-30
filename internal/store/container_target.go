package store

import (
	"database/sql"
	"time"
)

// ContainerTarget 是每个容器的更新模式：notify（手动确认）或 auto（发现新版自动更新）。
//
// 按 (node_id, name) 定位：node_id=0 是本机，>0 是对应的远程节点。
// 单独建表而不是塞进 images / node_containers：那两张表每轮全量替换，
// 模式放那里会被冲掉；而且容器还没进监控列表时就应该能预设模式。
// 按精确容器名匹配，不做正则、不做前缀。
type ContainerTarget struct {
	NodeID    int64
	Name      string
	Mode      string // notify / auto
	UpdatedAt time.Time
}

// ListContainerTargets 返回全部目标，按 (node_id, name) 排序（页面展示与判定都要稳定顺序）。
func (s *Store) ListContainerTargets() ([]ContainerTarget, error) {
	rows, err := s.db.Query(`SELECT node_id, name, mode, updated_at FROM container_targets ORDER BY node_id, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ContainerTarget
	for rows.Next() {
		var t ContainerTarget
		var ts int64
		if err := rows.Scan(&t.NodeID, &t.Name, &t.Mode, &ts); err != nil {
			return nil, err
		}
		t.UpdatedAt = tsToTime(ts)
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListAutoContainerTargets 返回某台机器上所有设成自动更新的容器名。
//
// node_id=0 查本机，>0 查对应节点；不跨节点回退 —— 同名容器在各台机器上
// 是否自动更新必须由用户分别决定，避免给本机设了自动更新就把远程同名容器也重建了。
func (s *Store) ListAutoContainerTargets(nodeID int64) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT name FROM container_targets WHERE node_id = ? AND mode = 'auto'`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// GetContainerTarget 读本机一个容器的模式。不存在时返回 ok=false。
func (s *Store) GetContainerTarget(name string) (ContainerTarget, bool, error) {
	return s.GetContainerTargetForNode(0, name)
}

// GetContainerTargetForNode 读指定机器上一个容器的模式。不存在时返回 ok=false。
func (s *Store) GetContainerTargetForNode(nodeID int64, name string) (ContainerTarget, bool, error) {
	var t ContainerTarget
	var ts int64
	err := s.db.QueryRow(
		`SELECT node_id, name, mode, updated_at FROM container_targets WHERE node_id = ? AND name = ?`,
		nodeID, name,
	).Scan(&t.NodeID, &t.Name, &t.Mode, &ts)
	if err == sql.ErrNoRows {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	t.UpdatedAt = tsToTime(ts)
	return t, true, nil
}

// SetContainerTarget 写入或更新本机一个容器的模式。
func (s *Store) SetContainerTarget(name, mode string) error {
	return s.SetContainerTargetForNode(0, name, mode)
}

// SetContainerTargetForNode 写入或更新指定机器上一个容器的模式。
func (s *Store) SetContainerTargetForNode(nodeID int64, name, mode string) error {
	if mode != "auto" && mode != "notify" {
		return ErrInvalidMode
	}
	_, err := s.db.Exec(
		`INSERT INTO container_targets(node_id, name, mode, updated_at) VALUES(?, ?, ?, ?)
		 ON CONFLICT(node_id, name) DO UPDATE SET mode = excluded.mode, updated_at = excluded.updated_at`,
		nodeID, name, mode, time.Now().Unix(),
	)
	return err
}

// DeleteContainerTarget 恢复本机容器为默认（手动）。删除不存在的目标不算错误。
func (s *Store) DeleteContainerTarget(name string) error {
	return s.DeleteContainerTargetForNode(0, name)
}

// DeleteContainerTargetForNode 恢复指定机器容器为默认（手动）。
func (s *Store) DeleteContainerTargetForNode(nodeID int64, name string) error {
	_, err := s.db.Exec(`DELETE FROM container_targets WHERE node_id = ? AND name = ?`, nodeID, name)
	return err
}

// ReplaceContainerTargets 整体替换**本机**目标表，供设置页「保存」一次提交。
//
// 只删 node_id=0 的行 —— 节点页独立维护各自的自动更新目标，
// 设置页保存绝不能把用户在节点上设的模式一起清掉。
func (s *Store) ReplaceContainerTargets(targets []ContainerTarget) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM container_targets WHERE node_id = 0`); err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO container_targets(node_id, name, mode, updated_at) VALUES(0, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	now := time.Now().Unix()
	for _, t := range targets {
		if t.Name == "" {
			continue
		}
		mode := t.Mode
		if mode != "auto" && mode != "notify" {
			mode = "notify"
		}
		if _, err := stmt.Exec(t.Name, mode, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteContainerTargetsForNode 节点被删除时清掉它名下的更新模式，避免残留。
func (s *Store) DeleteContainerTargetsForNode(nodeID int64) error {
	_, err := s.db.Exec(`DELETE FROM container_targets WHERE node_id = ?`, nodeID)
	return err
}

// AutoNotifyEvent 一条「自动更新成功」的流水。
//
// 汇总按「上次通知到现在」取窗口，所以必须逐条留时刻 ——
// 按自然日聚合会漏掉「昨天汇总之后、今天零点之前」的更新：
// 它们落在昨天那行，而昨天已经汇总过了，永远进不了任何一条汇总。
type AutoNotifyEvent struct {
	ID       int64
	At       time.Time
	Detail   string
	NodeName string // 空串表示 Hub（本机）
}

// AddAutoNotifyEvent 记一条自动更新成功流水，顺手清掉 30 天前的。
//
// at 以 Unix 毫秒落库：字符串比较只在时区偏移一致时才等于时间序，
// 用户换了时区（或历史库里存过别的偏移）就会排错。
// nodeName 为空表示 Hub 自己更新的容器，非空表示某台节点上的容器。
func (s *Store) AddAutoNotifyEvent(at time.Time, detail, nodeName string) error {
	if _, err := s.db.Exec(`INSERT INTO auto_notify_events(at, detail, node_name) VALUES(?, ?, ?)`,
		at.UnixMilli(), detail, nodeName); err != nil {
		return err
	}
	cutoff := at.AddDate(0, 0, -30).UnixMilli()
	_, _ = s.db.Exec(`DELETE FROM auto_notify_events WHERE at < ?`, cutoff)
	return nil
}

// ListAutoNotifyEvents 取窗口内（严格晚于 since）的流水，按写入顺序返回。
func (s *Store) ListAutoNotifyEvents(since time.Time) ([]AutoNotifyEvent, error) {
	rows, err := s.db.Query(
		`SELECT id, at, detail, node_name FROM auto_notify_events WHERE at > ? ORDER BY id`,
		since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AutoNotifyEvent
	for rows.Next() {
		var e AutoNotifyEvent
		var ms int64
		if err := rows.Scan(&e.ID, &ms, &e.Detail, &e.NodeName); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(ms)
		out = append(out, e)
	}
	return out, rows.Err()
}
