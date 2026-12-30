package notify

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/notify/feishu"
	"github.com/haihaipypy/autodocker/internal/store"
)

const dailyReportDivider = "━━━━━━━━━━━━━━"

// buildDailyReport 把窗口内的流水整理成「Hub 一组、每个节点各自一组」的日报。
//
// 返回三份内容：
//   - title/body：跨平台通用版（emoji + 分隔线），给 Telegram / 钉钉 / 企业微信；
//   - card：飞书卡片 2.0，带分区色、状态色与分隔线，可读性最好。
//
// 顺序固定 Hub 在前，节点按名称排序，组内保持流水原本的时间顺序。
func buildDailyReport(now, since time.Time, events []store.AutoNotifyEvent) (title, body string, card any) {
	window := fmt.Sprintf("统计区间：%s 至 %s（本机时间）",
		since.Format("2006-01-02 15:04"), now.Format("2006-01-02 15:04"))
	stamp := now.Format("01-02 15:04")

	if len(events) == 0 {
		head := "📊 自动更新日报 · " + stamp
		return head, window + "\n✅ 本区间内没有容器被自动更新。",
			feishu.BuildDailyReportCard(head, window, 0, nil)
	}

	groups := groupDailyEvents(events)
	total := len(events)
	head := fmt.Sprintf("📊 自动更新日报 · %s（%d 项）", stamp, total)

	var b strings.Builder
	b.WriteString(window)
	b.WriteString("\n✅ 共 " + fmt.Sprintf("%d", total) + " 项更新成功")
	for _, g := range groups {
		b.WriteString("\n" + dailyReportDivider + "\n")
		b.WriteString(dailyGroupLabel(g.NodeName) + " · " + fmt.Sprintf("%d 项", len(g.Lines)))
		for _, line := range g.Lines {
			b.WriteString("\n" + line)
		}
	}

	card = feishu.BuildDailyReportCard(head, window, total, groups)
	return head, b.String(), card
}

// groupDailyEvents 按 node_name 分组，Hub 固定第一组，节点按名称排序。
func groupDailyEvents(events []store.AutoNotifyEvent) []feishu.DailyGroup {
	byNode := map[string]*feishu.DailyGroup{}
	for _, e := range events {
		nodeName, detail := e.NodeName, e.Detail
		// 兼容升级前写下的老流水：当时节点名以「节点 · 容器：…」拼在明细里。
		// 不拆的话升级后第一份日报会把节点更新错放到 Hub 组。
		if nodeName == "" {
			if head, rest, ok := strings.Cut(detail, "："); ok {
				if prefix, name, ok := strings.Cut(head, " · "); ok && prefix != "" && name != "" {
					nodeName, detail = prefix, name+"："+rest
				}
			}
		}
		g := byNode[nodeName]
		if g == nil {
			g = &feishu.DailyGroup{NodeName: nodeName}
			byNode[nodeName] = g
		}
		g.Lines = append(g.Lines, e.At.Format("01-02 15:04")+" ✅ "+detail)
	}

	names := make([]string, 0, len(byNode))
	for name := range byNode {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == "" {
			return true
		}
		if names[j] == "" {
			return false
		}
		return names[i] < names[j]
	})

	out := make([]feishu.DailyGroup, 0, len(names))
	for _, name := range names {
		out = append(out, *byNode[name])
	}
	return out
}

// dailyGroupLabel 每组标题，Hub 与节点用不同图标，扫一眼就能分清。
func dailyGroupLabel(nodeName string) string {
	if nodeName == "" {
		return "🖥️ Hub（本机）"
	}
	return "🌐 节点 · " + nodeName
}

// buildAutoResultPush 构造单条自动更新即时通知（成功或失败）。
//
// 与日报共用 emoji、分隔线、颜色与「Hub / 节点」视觉语言，只给时间、节点、
// 容器、镜像和结果，不再用长句重复标题里的信息。飞书走卡片 2.0，其余渠道
// 用通用版正文。
func buildAutoResultPush(n *model.Notification, nodeName string, remote bool, failReason string) PushRequest {
	now := time.Now()
	stamp := now.Format("2006-01-02 15:04")
	failed := failReason != ""

	title := "✅ 自动更新完成 · " + now.Format("01-02 15:04")
	status := "✅ 更新成功"
	if failed {
		title = "❌ 自动更新失败 · " + now.Format("01-02 15:04")
		status = "❌ 更新失败"
	}

	detail := fmt.Sprintf("%s：更新成功", n.ContainerName)
	if n.LocalTag != "" && n.LatestTag != "" {
		detail = fmt.Sprintf("%s：%s → %s，更新成功", n.ContainerName, n.LocalTag, n.LatestTag)
	}
	imageRef := n.ImageRef
	if imageRef == "" {
		imageRef = "—"
	}

	group := dailyGroupLabel("")
	if remote {
		group = dailyGroupLabel(nodeName)
	}

	var b strings.Builder
	b.WriteString("🕒 " + stamp + "（本机时间）\n" + status)
	b.WriteString("\n" + dailyReportDivider + "\n" + group)
	if failed {
		b.WriteString("\n❌ " + n.ContainerName)
	} else {
		b.WriteString("\n✅ " + strings.TrimSuffix(detail, "，更新成功"))
	}
	b.WriteString("\n🐳 镜像：" + imageRef)
	b.WriteString("\n" + dailyReportDivider)
	if failed {
		b.WriteString("\n" + failReason)
		b.WriteString("\nAutoDocker · 可在更新历史查看完整日志")
	} else {
		b.WriteString("\nAutoDocker · 原有挂载、端口与网络配置保持不变")
	}

	return PushRequest{
		Title:      title,
		Body:       b.String(),
		FeishuCard: feishu.BuildAutoResultCard(title, stamp, nodeName, remote, detail, imageRef, failReason),
	}
}
