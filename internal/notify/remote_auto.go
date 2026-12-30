package notify

import (
	"context"
	"fmt"
	"time"

	"github.com/haihaipypy/autodocker/internal/hubproto"
	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/version"
)

// autoRemoteTrigger 标记「自动更新」落下的静默通知，与手动提醒区分开。
//
// 自动更新不推「是否更新」卡片，但要留一条 notification 记录用于版本去重
// 与节点结果回写；NodeOpEvent 收到 done/failed 时按这个标记走自动更新策略。
const autoRemoteTrigger = "auto"

// nodeAutoVersionKey 与 hubserver.notifyUpdates 的去重键保持同一口径：
// 有更高版本 tag 时按 tag，浮动 tag 内容变化时按远端摘要。
func nodeAutoVersionKey(c model.NodeContainer) string {
	if c.LatestTag != "" {
		return "tag:" + c.LatestTag
	}
	if c.RemoteDigest != "" {
		return "digest:" + c.RemoteDigest
	}
	return ""
}

// AutoUpdateRemote 执行节点设备上命中「自动更新」目标的容器。
//
// 与本机自动更新（scanner → AutoUpdate）走同一套结果通知策略，但下发路径
// 不同：本机走 updater.Run，节点由 Hub 下发指令、Agent 自己重建并回传进度。
//
// 几个必须守住的点：
//   - 开机延时窗口：Agent 一连上就扫描上报，不能绕过本机那 10 分钟延时；
//   - 每台节点同时只跑一个判定协程，且下发前看 Busy —— 撞上 Agent 那把锁
//     会报「已有更新任务正在执行」，静默跳过等下一轮即可；
//   - 下发前落一条 card_state=updating 的静默通知（带 version_key），既防
//     下一轮重复下发，又让 NodeOpEvent 能把 done/failed 对上这条记录；
//   - 一轮一台机器只下发一个：等 Agent 报完结果的下一轮再处理其余候选，
//     避免同一节点多个容器一起下发。
func (s *Service) AutoUpdateRemote(ctx context.Context, nodeID int64, nodeName string, list []model.NodeContainer) {
	if nodeID <= 0 || len(list) == 0 {
		return
	}
	if s.startupAt != nil && time.Now().Before(s.startupAt()) {
		return
	}
	s.autoRemoteMu.Lock()
	if s.autoRemoteRunning[nodeID] {
		s.autoRemoteMu.Unlock()
		return
	}
	if s.autoRemoteRunning == nil {
		s.autoRemoteRunning = map[int64]bool{}
	}
	s.autoRemoteRunning[nodeID] = true
	s.autoRemoteMu.Unlock()
	defer func() {
		s.autoRemoteMu.Lock()
		delete(s.autoRemoteRunning, nodeID)
		s.autoRemoteMu.Unlock()
	}()

	s.remoteMu.RLock()
	r := s.remote
	s.remoteMu.RUnlock()
	if r == nil {
		return
	}

	for _, c := range list {
		// 只处理容器维度、正在跑、且有明确新版本的项；与手动提醒的口径一致。
		if c.Ignored || c.ContainerID == "" || (c.Origin != "" && c.Origin != model.OriginContainer) {
			continue
		}
		var kind model.NotificationKind
		switch c.Status {
		case model.StatusNewTag:
			kind = model.NotifNewTag
		case model.StatusUpdatePending:
			kind = model.NotifNewVersion
		default:
			continue
		}
		key := nodeAutoVersionKey(c)
		if key == "" {
			continue
		}
		if ok, err := s.st.HasNodeNotificationKey(nodeID, c.ContainerID, key); err != nil {
			s.log.Warn("查询节点自动更新去重失败", "node", nodeName, "container", c.ContainerName, "err", err)
			continue
		} else if ok {
			continue
		}
		if r.Busy(nodeID) {
			return // 有手动或自动更新正在跑，等下一轮上报再看
		}

		where := nodeName
		if where == "" {
			where = "远程节点"
		}
		n := &model.Notification{
			ImageRef:      c.ImageRef,
			ContainerID:   c.ContainerID,
			ContainerName: c.ContainerName,
			NodeID:        nodeID,
			NodeName:      nodeName,
			VersionKey:    key,
			Kind:          kind,
			CardState:     model.CardUpdating,
			TriggeredBy:   autoRemoteTrigger,
			Read:          true, // 静默记录，不占未读角标
			LocalSummary:  version.ShortDigest(c.LocalDigest),
			RemoteSummary: version.ShortDigest(c.RemoteDigest),
			LocalTag:      c.LocalTag,
			LatestTag:     c.LatestTag,
			Aliases:       c.Aliases,
			MemberCount:   1,
		}
		if _, err := s.st.CreateNotification(n); err != nil {
			s.log.Warn("写入节点自动更新记录失败", "node", nodeName, "container", c.ContainerName, "err", err)
			continue
		}
		msg, resolved, err := r.UpdateContainer(nodeID, c.ContainerID, c.ContainerName, hubproto.TriggerAuto)
		if err != nil {
			detail := "在 " + where + " 上自动更新失败：" + err.Error()
			if serr := s.st.SetNotificationCardResult(n.ID, model.CardFailed, detail); serr != nil {
				s.log.Warn("写回节点自动更新失败状态失败", "id", n.ID, "err", serr)
			}
			s.notifyAutoRemoteResult(ctx, n, detail, true)
			continue
		}
		if resolved != nil && resolved.ContainerID != "" && resolved.ContainerID != n.ContainerID {
			if serr := s.st.RealignNotificationContainer(n.ID, n.ContainerName, resolved.ContainerID); serr != nil {
				s.log.Warn("对齐节点自动更新的容器编号失败", "id", n.ID, "err", serr)
			}
		}
		s.log.Info("已下发节点自动更新", "node", nodeName, "container", c.ContainerName, "msg", msg)
		return
	}
}

// notifyAutoRemoteResult 按全局自动更新策略推送节点更新结果。
//
// 成功：always 即时推、daily 累加到流水账本、never 不推；失败始终推一条，
// 静默失败没人发现。与本机 notifyAutoResult 共用同一策略与账本。
func (s *Service) notifyAutoRemoteResult(ctx context.Context, n *model.Notification, detail string, failed bool) {
	where := n.NodeName
	if where == "" {
		where = "远程节点"
	}
	if failed {
		s.log.Warn("节点自动更新失败", "node", where, "container", n.ContainerName, "err", detail)
		pushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, perr := s.Push(pushCtx, buildAutoResultPush(n, where, true, detail)); perr != nil {
			s.log.Warn("节点自动更新失败告警推送失败", "err", perr)
		}
		return
	}

	switch s.getAutoNotifyPolicy() {
	case model.AutoNotifyNever:
		return
	case model.AutoNotifyDaily:
		// 节点名单独落列，日报按节点分组展示，不再拼进明细里。
		line := fmt.Sprintf("%s：%s → %s，更新成功", n.ContainerName, n.LocalTag, n.LatestTag)
		if n.LatestTag == "" {
			line = fmt.Sprintf("%s：更新成功", n.ContainerName)
		}
		if e := s.st.AddAutoNotifyEvent(time.Now(), line, where); e != nil {
			s.log.Warn("记录节点自动更新汇总失败", "err", e)
		}
		return
	}

	pushCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, perr := s.Push(pushCtx, buildAutoResultPush(n, where, true, "")); perr != nil {
		s.log.Warn("节点自动更新结果推送失败", "err", perr)
	}
}
