package store

import (
	"database/sql"
	"time"
)

// ContainerTarget 是每个容器的更新模式：notify（手动确认）或 auto（发现新版自动更新）。
//
// 单独建表而不是塞进 images：节点容器快照每轮全量替换，模式放那里会被冲掉；
// 而且容器还没进监控列表时就应该能预设模式。按精确容器名匹配，不做正则、不做前缀。
type ContainerTarget struct {
	Name      string
	Mode      string // notify / auto
	UpdatedAt time.Time
}

// ListContainerTargets 返回全部目标，按名字排序（页面展示与批量下发都要稳定顺序）。
func (s *Store) ListContainerTargets() ([]ContainerTarget, error) {
	rows, err := s.db.Query(`SELECT name, mode, updated_at FROM container_targets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ContainerTarget
	for rows.Next() {
		var t ContainerTarget
		var ts int64
		if err := rows.Scan(&t.Name, &t.Mode, &ts); err != nil {
			return nil, err
		}
		t.UpdatedAt = tsToTime(ts)
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetContainerTarget 读单个容器的模式。不存在时返回 ok=false。
func (s *Store) GetContainerTarget(name string) (ContainerTarget, bool, error) {
	var t ContainerTarget
	var ts int64
	err := s.db.QueryRow(`SELECT name, mode, updated_at FROM container_targets WHERE name = ?`, name).
		Scan(&t.Name, &t.Mode, &ts)
	if err == sql.ErrNoRows {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	t.UpdatedAt = tsToTime(ts)
	return t, true, nil
}

// SetContainerTarget 写入或更新一个容器的模式。
func (s *Store) SetContainerTarget(name, mode string) error {
	if mode != "auto" && mode != "notify" {
		return ErrInvalidMode
	}
	_, err := s.db.Exec(
		`INSERT INTO container_targets(name, mode, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET mode = excluded.mode, updated_at = excluded.updated_at`,
		name, mode, time.Now().Unix(),
	)
	return err
}

// DeleteContainerTarget 恢复为默认（手动）。删除不存在的目标不算错误。
func (s *Store) DeleteContainerTarget(name string) error {
	_, err := s.db.Exec(`DELETE FROM container_targets WHERE name = ?`, name)
	return err
}

// ReplaceContainerTargets 整体替换目标表，供设置页「保存」一次提交。
func (s *Store) ReplaceContainerTargets(targets []ContainerTarget) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM container_targets`); err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO container_targets(name, mode, updated_at) VALUES(?, ?, ?)`)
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

// AutoNotifyEvent 一条「自动更新成功」的流水。
//
// 汇总按「上次通知到现在」取窗口，所以必须逐条留时刻 ——
// 按自然日聚合会漏掉「昨天汇总之后、今天零点之前」的更新：
// 它们落在昨天那行，而昨天已经汇总过了，永远进不了任何一条汇总。
type AutoNotifyEvent struct {
	ID     int64
	At     time.Time
	Detail string
}

// AddAutoNotifyEvent 记一条自动更新成功流水，顺手清掉 30 天前的。
//
// at 以 Unix 毫秒落库：字符串比较只在时区偏移一致时才等于时间序，
// 用户换了时区（或历史库里存过别的偏移）就会排错。
func (s *Store) AddAutoNotifyEvent(at time.Time, detail string) error {
	if _, err := s.db.Exec(`INSERT INTO auto_notify_events(at, detail) VALUES(?, ?)`,
		at.UnixMilli(), detail); err != nil {
		return err
	}
	cutoff := at.AddDate(0, 0, -30).UnixMilli()
	_, _ = s.db.Exec(`DELETE FROM auto_notify_events WHERE at < ?`, cutoff)
	return nil
}

// ListAutoNotifyEvents 取窗口内（严格晚于 since）的流水，按写入顺序返回。
func (s *Store) ListAutoNotifyEvents(since time.Time) ([]AutoNotifyEvent, error) {
	rows, err := s.db.Query(
		`SELECT id, at, detail FROM auto_notify_events WHERE at > ? ORDER BY id`,
		since.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AutoNotifyEvent
	for rows.Next() {
		var e AutoNotifyEvent
		var ms int64
		if err := rows.Scan(&e.ID, &ms, &e.Detail); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(ms)
		out = append(out, e)
	}
	return out, rows.Err()
}
