package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/haihaipypy/autodocker/internal/model"
)

const taskCols = `id, notification_id, image_ref, container_id, container_name,
	node_id, node_name, new_container_id,
	status, triggered_by, log, error, backup_name, started_at, finished_at, created_at`

func scanTask(sc rowScanner) (model.Task, error) {
	var (
		t          model.Task
		startedAt  int64
		finishedAt int64
		createdAt  int64
	)
	err := sc.Scan(
		&t.ID, &t.NotificationID, &t.ImageRef, &t.ContainerID, &t.ContainerName,
		&t.NodeID, &t.NodeName, &t.NewContainerID,
		&t.Status, &t.TriggeredBy, &t.Log, &t.Error, &t.BackupName,
		&startedAt, &finishedAt, &createdAt,
	)
	if err != nil {
		return t, err
	}
	t.StartedAt = tsToTimePtr(startedAt)
	t.FinishedAt = tsToTimePtr(finishedAt)
	t.CreatedAt = tsToTime(createdAt)
	return t, nil
}

// CreateTask 创建更新任务。
func (s *Store) CreateTask(t *model.Task) (int64, error) {
	now := time.Now()
	if t.Status == "" {
		t.Status = model.TaskPending
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = now
	}
	var id int64
	err := s.db.QueryRow(`
		INSERT INTO tasks(notification_id, image_ref, container_id, container_name,
			node_id, node_name, status, triggered_by, log, error, backup_name, created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		RETURNING id`,
		t.NotificationID, t.ImageRef, t.ContainerID, t.ContainerName,
		t.NodeID, t.NodeName,
		string(t.Status), t.TriggeredBy, t.Log, t.Error, t.BackupName, timeToTs(t.CreatedAt),
	).Scan(&id)
	if err != nil {
		return 0, err
	}
	t.ID = id
	return id, nil
}

// GetTask 按主键读取任务。
func (s *Store) GetTask(id int64) (*model.Task, error) {
	t, err := scanTask(s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// ListTasks 列出更新任务，最新在前。
func (s *Store) ListTasks(limit int) ([]model.Task, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// StartTask 把任务置为执行中并记录起始时间与备份容器名。
func (s *Store) StartTask(id int64, backupName string) error {
	now := timeToTs(time.Now())
	_, err := s.db.Exec(`UPDATE tasks SET status = ?, started_at = ?, backup_name = ? WHERE id = ?`,
		string(model.TaskRunning), now, backupName, id)
	return err
}

// AppendTaskLog 追加一行运行日志。
func (s *Store) AppendTaskLog(id int64, line string) error {
	if line == "" {
		return nil
	}
	if len(line) > 4000 {
		line = line[:4000]
	}
	_, err := s.db.Exec(`UPDATE tasks SET log = log || ? WHERE id = ?`, line+"\n", id)
	return err
}

// FinishTask 结束任务并写入终态。
func (s *Store) FinishTask(id int64, status model.TaskStatus, newContainerID, errMsg string) error {
	_, err := s.db.Exec(`UPDATE tasks SET status = ?, new_container_id = ?, error = ?, finished_at = ? WHERE id = ?`,
		string(status), newContainerID, errMsg, timeToTs(time.Now()), id)
	return err
}

// HasRunningTask 判断某容器是否已有进行中的更新任务，防止重复触发。
func (s *Store) HasRunningTask(containerID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE container_id = ? AND status IN (?, ?)`,
		containerID, string(model.TaskPending), string(model.TaskRunning)).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// BackfillAutoTaskTriggers 把老库里统一记成 hub 的「节点自动更新」任务认回来。
//
// 2.4.9 之前 Hub 下发的自动与手动更新都落 triggered_by='hub'，单看任务表分不出来；
// 但自动更新下发前必建一条 triggered_by='auto' 的静默通知，daily 策略成功时还会
// 记一条 auto_notify_events 流水。按「容器名 + 节点名 + 时刻」对上就能精确回填，
// 避免把自动更新误标成「节点手动更新」。只改历史 hub 记录，不碰已区分过的新数据。
func (s *Store) BackfillAutoTaskTriggers() (int64, error) {
	type autoMark struct {
		containerName string
		nodeName      string
		at            int64 // Unix 秒
		byFinished    bool  // 通知对齐开始的时刻，流水对齐结束的时刻
	}
	var marks []autoMark

	nRows, err := s.db.Query(`SELECT container_name, node_name, created_at FROM notifications WHERE triggered_by = 'auto'`)
	if err != nil {
		return 0, err
	}
	for nRows.Next() {
		var m autoMark
		if err := nRows.Scan(&m.containerName, &m.nodeName, &m.at); err != nil {
			nRows.Close()
			return 0, err
		}
		marks = append(marks, m)
	}
	if err := nRows.Err(); err != nil {
		nRows.Close()
		return 0, err
	}
	nRows.Close()

	// 流水兜底：2.4.8 之前没有 node_name 列，节点名拼在 detail 开头。
	eRows, err := s.db.Query(`SELECT at, detail, node_name FROM auto_notify_events`)
	if err != nil {
		return 0, err
	}
	for eRows.Next() {
		var ms int64
		var detail, nodeName string
		if err := eRows.Scan(&ms, &detail, &nodeName); err != nil {
			eRows.Close()
			return 0, err
		}
		idx := strings.Index(detail, "：")
		if idx <= 0 {
			continue
		}
		head := detail[:idx]
		if p := strings.LastIndex(head, " · "); p >= 0 {
			if nodeName == "" {
				nodeName = head[:p]
			}
			head = head[p+len(" · "):]
		}
		marks = append(marks, autoMark{
			containerName: head,
			nodeName:      nodeName,
			at:            ms / 1000,
			byFinished:    true,
		})
	}
	if err := eRows.Err(); err != nil {
		eRows.Close()
		return 0, err
	}
	eRows.Close()
	if len(marks) == 0 {
		return 0, nil
	}

	tRows, err := s.db.Query(`SELECT id, container_name, node_name, created_at, finished_at FROM tasks WHERE triggered_by = 'hub'`)
	if err != nil {
		return 0, err
	}
	var ids []int64
	for tRows.Next() {
		var id, createdAt, finishedAt int64
		var name, nodeName string
		if err := tRows.Scan(&id, &name, &nodeName, &createdAt, &finishedAt); err != nil {
			tRows.Close()
			return 0, err
		}
		for _, m := range marks {
			if m.containerName != name || m.containerName == "" {
				continue
			}
			// 老流水里节点名为空或「远程节点」时不校验节点，避免误漏。
			if m.nodeName != "" && m.nodeName != "远程节点" && m.nodeName != nodeName {
				continue
			}
			at := createdAt
			if m.byFinished {
				at = finishedAt
			}
			if at <= 0 || abs64(m.at-at) > 180 {
				continue
			}
			ids = append(ids, id)
			break
		}
	}
	if err := tRows.Err(); err != nil {
		tRows.Close()
		return 0, err
	}
	tRows.Close()

	for _, id := range ids {
		if _, err := s.db.Exec(`UPDATE tasks SET triggered_by = 'hub_auto' WHERE id = ?`, id); err != nil {
			return 0, err
		}
	}
	return int64(len(ids)), nil
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// RecoverStaleTasks 把重启前遗留的「执行中」任务标记为失败，
// 避免重启后状态永远卡在 running。
func (s *Store) RecoverStaleTasks() (int64, error) {
	res, err := s.db.Exec(
		`UPDATE tasks SET status = ?, error = ?, finished_at = ? WHERE status IN (?, ?)`,
		string(model.TaskFailed), "服务重启，任务中断", timeToTs(time.Now()),
		string(model.TaskPending), string(model.TaskRunning),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
