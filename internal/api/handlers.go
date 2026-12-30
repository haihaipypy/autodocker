package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/haihaipypy/autodocker/internal/dockerx"
	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/notify"
	"github.com/haihaipypy/autodocker/internal/notify/dingtalk"
	"github.com/haihaipypy/autodocker/internal/notify/telegram"
	"github.com/haihaipypy/autodocker/internal/notify/wecom"
	"github.com/haihaipypy/autodocker/internal/registry"
	"github.com/haihaipypy/autodocker/internal/scanner"
	"github.com/haihaipypy/autodocker/internal/selfcheck"
	"github.com/haihaipypy/autodocker/internal/store"
	"github.com/haihaipypy/autodocker/internal/updater"
)

// handleHealth 健康检查。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeOK(w, map[string]any{
		"status":        "ok",
		"time":          time.Now().Format(time.RFC3339),
		"scanning":      s.sc.Busy(),
		"updating":      s.up.Busy(),
		"scan_interval": s.LoadSettings().ScanInterval,
	})
}

// handleStats 仪表盘统计。
// handleStats 首页那排数字。
//
// 口径是**容器**，不是镜像：用户想知道「我这些容器有几个该更新」，
// 而不是「磁盘上躺了多少层」。以前把全部镜像都算进去，总数 15、
// 有更新 + 可选更新 + 已是最新 却只有 8，对不上，看着像统计坏了。
// 本机镜像里本来就含没人用的悬空层和纯粹的远端监控项，它们不属于「监控中」。
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	byStatus, err := s.st.CountImagesByStatus(model.OriginContainer)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "统计容器失败: "+err.Error())
		return
	}
	unread, err := s.st.CountUnread()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "统计未读失败: "+err.Error())
		return
	}
	var lastScan *model.Scan
	if sc, lerr := s.st.LastScan(); lerr == nil {
		lastScan = sc
	}
	total := 0
	for _, n := range byStatus {
		total += n
	}
	// 读不到 Docker 时给 null，前端显示「—」，不给假的 0
	var unusedImages any
	if n, ok := s.unusedImageCount(r.Context()); ok {
		unusedImages = n
	}
	// 远程节点的待更新数一起回给前端：首页那格「有更新」要的是「我这台 + 所有节点」。
	// 汇总放在服务端做，前端就不用为了一个数字先去拉一遍节点列表（那个接口很重，
	// 每台节点都带着整份容器快照）。
	nodeContainers, nodeUpdates, nerr := s.st.NodeUpdateTotals()
	if nerr != nil {
		s.log.Warn("统计节点更新数失败", "err", nerr)
	}
	// 首页「待更新」区的卡片明细：本机那份前端自己有，节点这份得从库里带出来。
	// 只取「可更新」两项、且只取由容器发现的那部分 —— 口径与 NodeUpdateTotals 完全一致，
	// 否则角标说 2 个、卡片只画出 1 张，用户又要怀疑数字是错的。
	nodePending := []model.NodeContainerView{}
	if allNC, ncerr := s.st.ListAllNodeContainers(); ncerr != nil {
		s.log.Warn("读取节点待更新明细失败", "err", ncerr)
	} else {
		for _, c := range allNC {
			if c.Origin == model.OriginContainer &&
				(c.Status == model.StatusUpdatePending || c.Status == model.StatusNewTag) {
				nodePending = append(nodePending, c)
			}
		}
	}
	writeOK(w, map[string]any{
		"total":            total,
		"up_to_date":       byStatus[string(model.StatusUpToDate)],
		"update_available": byStatus[string(model.StatusUpdatePending)],
		"new_version_tag":  byStatus[string(model.StatusNewTag)],
		// 远程节点汇总。前端把它们加进「有更新」那一格，同时在标签上注明
		// 其中有多少来自节点 —— 否则用户点进容器页只数出本机那几个，会以为算错了。
		"node_containers":   nodeContainers,
		"node_update":       nodeUpdates,
		"node_pending":      nodePending,
		"unused_images":     unusedImages,
		"unknown":           byStatus[string(model.StatusUnknown)],
		"ignored":           byStatus[string(model.StatusIgnored)],
		"unread":            unread,
		"last_scan":         lastScan,
		"scanning":          s.sc.Busy(),
		"updating":          s.up.Busy(),
		"feishu_configured": s.nt.Feishu().Configured(),
		"feishu_longconn":   s.nt.LongConnRunning(),
		"telegram_polling":  s.nt.TelegramPolling(),
		"notify_channel":    string(s.nt.EffectiveChannel()),
		// notify_ready = 当前渠道「连 chat_id 都填了」。前端不必自己复刻一遍
		// 各渠道的必填项 —— 「配没配好」与「推不推得出去」是两件事。
		"notify_ready": s.nt.NotifyReady(),
		// 两个渠道可能同时配好，顶栏要说清「哪些已连接、哪些连不上」，所以给列表。
		"notify_channels": s.nt.ChannelStatuses(),
		"auth_enabled":    s.AuthEnabled(),
		// 首启标记：还没设账号密码时前端要把登录层切成设置界面。
		// 这个接口在没密码时也被放行，否则页面根本拿不到信号。
		"setup_required": !s.AuthEnabled(),
	})
}

// unusedImageCount 数出「磁盘上没人用」的镜像有几个。
//
// 口径与镜像页的「未使用」一致：按镜像 ID 去重（一个镜像挂多个 tag 只算一个），
// 悬空层也算在内 —— 从「能不能清掉省空间」的角度看，它跟没容器引用的镜像是一回事。
// 只认 Docker 里真实存在的镜像，库里那些纯远端盯梢项不算。
//
// 首页每 5 秒回查一次 stats，而这个数要问 Docker（翻镜像列表 + 容器列表），
// 所以加一层 15 秒的短缓存。读不到 Docker 时返回 false，前端显示「—」——
// 报一个假的 0（「没有可清理的」）比不显示更容易误导人。
func (s *Server) unusedImageCount(ctx context.Context) (int, bool) {
	s.unusedMu.Lock()
	defer s.unusedMu.Unlock()

	if !s.unusedAt.IsZero() && time.Since(s.unusedAt) < 15*time.Second {
		return s.unusedCount, s.unusedOK
	}
	// 失败也要记时间：Docker 长期读不到时，否则每 5 秒就重试一次、刷满日志。
	s.unusedAt = time.Now()

	containers, err := s.dk.ListContainers(ctx)
	if err != nil {
		s.log.Warn("统计未使用镜像时列举容器失败", "err", err)
		s.unusedOK = false
		return s.unusedCount, false
	}
	inUse := map[string]bool{}
	for _, c := range containers {
		if c.ImageID != "" {
			inUse[c.ImageID] = true
		}
	}
	images, err := s.dk.ListImages(ctx)
	if err != nil {
		s.log.Warn("统计未使用镜像时列举镜像失败", "err", err)
		s.unusedOK = false
		return s.unusedCount, false
	}
	s.unusedCount, s.unusedOK = countUnusedImages(images, inUse), true
	return s.unusedCount, s.unusedOK
}

// countUnusedImages 纯计数，口径见 unusedImageCount。
// 一个镜像挂多个 tag 也只算一个；只要还有任何容器（含已停止）引用它的 ID
// 就算「在用」—— 这种镜像 `docker rmi` 本来也删不掉。
func countUnusedImages(images []dockerx.Image, usedIDs map[string]bool) int {
	counted := map[string]bool{}
	n := 0
	for _, img := range images {
		if img.ID == "" || usedIDs[img.ID] || counted[img.ID] {
			continue
		}
		counted[img.ID] = true
		n++
	}
	return n
}

// splitContainerImageUsage 把容器占用的镜像按「仍在监控 / 已排除」分成两组。
//
// 镜像页只隐藏**只被已排除容器占用**的镜像：容器页点了「移除监控」，
// 镜像页还挂着同一份镜像，用户会以为没排除干净。反过来，只要还有一个
// 正常容器在用，这就是共用镜像，必须照常显示。
// ID 来自 Docker，引用是容器里 ImageID 缺失时的兜底，两边都要收。
func splitContainerImageUsage(containers []dockerx.Container, excluded []string) (excludedIDs, excludedRefs, activeIDs, activeRefs map[string]bool) {
	excludedIDs = map[string]bool{}
	excludedRefs = map[string]bool{}
	activeIDs = map[string]bool{}
	activeRefs = map[string]bool{}
	names := map[string]bool{}
	for _, name := range excluded {
		if name = strings.TrimSpace(name); name != "" {
			names[name] = true
		}
	}
	for _, c := range containers {
		ids, refs := activeIDs, activeRefs
		if names[strings.TrimPrefix(c.Name, "/")] {
			ids, refs = excludedIDs, excludedRefs
		}
		if c.ImageID != "" {
			ids[c.ImageID] = true
		}
		if c.Image != "" {
			refs[c.Image] = true
		}
	}
	return
}

// onlyExcludedImage 判断一条镜像记录是否只被已排除容器占用。
func onlyExcludedImage(id, ref string, exIDs, exRefs, acIDs, acRefs map[string]bool) bool {
	if !exIDs[id] && !exRefs[ref] {
		return false
	}
	return !acIDs[id] && !acRefs[ref]
}

// handleListContainers 容器列表：一条记录对应一个容器。
func (s *Server) handleListContainers(w http.ResponseWriter, r *http.Request) {
	imgs, err := s.st.ListImages(model.OriginContainer)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"items": imgs, "total": len(imgs)})
}

// handleListImages 镜像列表：本机真实存在的镜像，加上只做远端盯梢的监控项。
//
// 与容器列表分开是有实在理由的：镜像是「占磁盘的东西」，关心用了多少空间、
// 能不能清掉、本地这份落后没有；容器是「正在跑的东西」，关心要不要重建。
// 早先把两者揉在同一个列表里，才会出现「这到底是镜像还是容器」的困惑。
func (s *Server) handleListImages(w http.ResponseWriter, r *http.Request) {
	items, err := s.collectLocalImages(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取镜像列表失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"items": items, "total": len(items)})
}

// collectLocalImages 组装镜像列表：以 Docker 里真实存在的镜像为主，
// 叠上库里记的检测状态；库里还有、本机已经没有的，就是纯远端监控项。
func (s *Server) collectLocalImages(ctx context.Context) ([]model.LocalImage, error) {
	records, err := s.st.ListImages()
	if err != nil {
		return nil, err
	}
	// 同一个引用可能既有容器记录又有镜像记录，取「检测结果更有信息量」的那条。
	// 纯远端项本机没有镜像，进不了这张索引，它们在下面第二段单独列。
	byRef := map[string]*model.Image{}
	for i := range records {
		rec := &records[i]
		if rec.Origin == model.OriginWatch {
			continue
		}
		if prev, ok := byRef[rec.Reference]; !ok || statusRank(rec.Status) < statusRank(prev.Status) {
			byRef[rec.Reference] = rec
		}
	}

	// 哪些镜像正被容器使用 —— 既决定「使用中 / 未使用」，也决定能不能删。
	inUseID := map[string]bool{}
	usedBy := map[string][]string{}
	containers, cerr := s.dk.ListContainers(ctx)
	if cerr == nil {
		for _, c := range containers {
			if c.ImageID != "" {
				inUseID[c.ImageID] = true
			}
			if c.Image != "" {
				usedBy[c.Image] = append(usedBy[c.Image], c.Name)
			}
		}
	} else {
		s.log.Warn("列举容器失败，镜像的使用状态可能不准", "err", cerr)
	}

	// 「移除监控」只把容器从容器页拿掉还不够：镜像页直接列 Docker 里的镜像，
	// 那份镜像还在，用户会以为没排除干净。这里按容器名分出「只被已排除容器
	// 占用」的镜像，整行隐藏；但别的容器还在用的共用镜像、以及用户手动配的
	// 远端盯梢项都要保留。
	excludedIDs, excludedRefs, activeIDs, activeRefs := splitContainerImageUsage(containers, s.LoadSettings().ExcludedContainers)
	for _, raw := range s.cfg.Watch {
		if raw = strings.TrimSpace(raw); raw != "" {
			activeRefs[raw] = true
		}
	}
	for i := range records {
		if records[i].Origin == model.OriginWatch {
			activeRefs[records[i].Reference] = true
		}
	}

	out := []model.LocalImage{}
	seen := map[string]bool{}

	images, ierr := s.dk.ListImages(ctx)
	if ierr != nil {
		// Docker 读不到时退化成「只显示库里的记录」，总好过把整页拉白。
		s.log.Warn("列举本机镜像失败", "err", ierr)
	}
	for _, img := range images {
		tags := img.Tags
		dangling := len(tags) == 0
		if dangling {
			tags = []string{""}
		}
		for _, tag := range tags {
			if onlyExcludedImage(img.ID, tag, excludedIDs, excludedRefs, activeIDs, activeRefs) {
				continue
			}
			row := model.LocalImage{
				ID: img.ID, Reference: tag,
				SizeBytes: img.Size, Created: img.Created, Dangling: dangling,
				InUsed: inUseID[img.ID],
			}
			key := tag
			if dangling {
				key = img.ID
				// 悬空镜像在 Docker 里没有 tag，`docker images` 也只显示 <none>；
				// 但它构建时写进配置的 OCI 标签还在，不少镜像会留着
				// org.opencontainers.image.title 或 source（源码仓库地址）。
				// 挖得到就拿来当名字，挖不到留空 —— 前端会退回显示短 ID，
				// 一屏好几个「未命名」照样分不清谁是谁。
				row.Name = labelImageName(img)
			} else {
				row.Name, row.Tag = splitImageTag(tag)
				if names := usedBy[tag]; len(names) > 0 {
					row.UsedBy = names
				}
			}
			if rec, ok := byRef[key]; ok {
				fillCheckState(&row, rec)
			}
			seen[key] = true
			out = append(out, row)
		}
	}

	// Docker 里没有对应镜像、库里却还留着的记录，也要列出来。
	// 它们有两种可能：WATCH 配的纯远端盯梢项，或者 Docker 暂时读不到 /
	// 镜像已被手工删掉但还没重新扫描。无论哪种，藏着都比显示出来更糟 ——
	// 页面会凭空少掉几行，用户根本不知道发生过什么。
	for i := range records {
		rec := &records[i]
		if rec.Origin == model.OriginContainer || seen[rec.Reference] {
			continue
		}
		// 远端盯梢项在上面已标记为「仍在监控」，不会被这里误藏。
		if onlyExcludedImage(rec.ImageID, rec.Reference, excludedIDs, excludedRefs, activeIDs, activeRefs) {
			continue
		}
		seen[rec.Reference] = true
		row := model.LocalImage{ID: rec.Reference, Reference: rec.Reference}
		if rec.Origin == model.OriginLocal {
			if rec.ImageID != "" {
				row.ID = rec.ImageID
			}
			row.SizeBytes = rec.SizeBytes
			row.Created = rec.ImageCreated
		}
		fillCheckState(&row, rec)
		// 悬空镜像的 reference 本身就是一个镜像 ID，拆不出名字，也不该硬拆
		if !row.Dangling {
			row.Name, row.Tag = splitImageTag(rec.Reference)
		}
		out = append(out, row)
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ra, rb := statusRank(a.Status), statusRank(b.Status); ra != rb {
			return ra < rb
		}
		// 未使用的排在前面：它们才是「清理镜像」要处理的对象
		if a.InUsed != b.InUsed {
			return !a.InUsed
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Tag < b.Tag
	})
	return out, nil
}

// fillCheckState 把库里的检测状态贴到镜像行上。
func fillCheckState(row *model.LocalImage, rec *model.Image) {
	row.Status = rec.Status
	row.LatestTag = rec.LatestTag
	row.LastError = rec.LastError
	row.MonitorID = rec.ID
	row.CheckMode = string(rec.Mode)
	row.RemoteOnly = rec.Origin == model.OriginWatch
	if rec.Dangling {
		row.Dangling = true
	}
}

// statusRank 越小越该被优先看见，用于排序，也用于「同一引用留哪条记录」的取舍。
func statusRank(st model.Status) int {
	switch st {
	case model.StatusUpdatePending:
		return 0
	case model.StatusNewTag:
		return 1
	case "":
		return 2
	case model.StatusUnknown:
		return 3
	case model.StatusUpToDate:
		return 4
	default:
		return 5
	}
}

// splitImageTag 拆出镜像名与 tag。
func splitImageTag(ref string) (name, tag string) {
	if ref == "" {
		return "", ""
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	// 没写 tag 的引用，Docker 一律当作 latest
	return ref, "latest"
}

// labelImageName 尽力为悬空镜像找回一个可读的名字。
//
// 悬空镜像（RepoTags 为空）在 Docker 里没有任何 tag，`docker images` 也只显示
// <none>，所以「镜像名」确实取不到。但镜像**构建时写进 Config 的标签**会一直
// 留着，其中 org.opencontainers.image.title / source 这类往往带着原始名字或
// 源码仓库地址 —— 这是找回名字最靠谱的一条路。
//
// 按「越像镜像名的越优先」依次尝试，全都没有就返回空串。**绝不自造名字**：
// 编一个看着像模像样的名字出来，比诚实地显示短 ID 更糟。
func labelImageName(img dockerx.Image) string {
	// 直接就是名字的标签
	for _, key := range []string{
		"org.opencontainers.image.title",
		"org.label-schema.name",
		"org.opencontainers.image.ref.name",
	} {
		if v := strings.TrimSpace(img.Labels[key]); v != "" {
			if name, _ := splitImageTag(v); name != "" {
				return name
			}
		}
	}
	// source / vcs-url 一般是源码仓库地址，取最后一段当名字
	for _, key := range []string{
		"org.opencontainers.image.source",
		"org.label-schema.vcs-url",
	} {
		if v := strings.TrimSpace(img.Labels[key]); v != "" {
			if name := lastPathSegment(v); name != "" {
				return name
			}
		}
	}
	// 摘要引用形如 alpine@sha256:…，能取到仓库名
	for _, d := range img.RepoDigests {
		if i := strings.Index(d, "@"); i > 0 {
			if name, _ := splitImageTag(d[:i]); name != "" {
				return name
			}
		}
	}
	return ""
}

// lastPathSegment 取 URL / 路径的最后一段，并去掉 .git 后缀。
func lastPathSegment(s string) string {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	s = strings.TrimSuffix(s, ".git")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

type addImageReq struct {
	Reference string `json:"reference"`
}

// handleAddImage 手动添加一个纯远端监控项。
func (s *Server) handleAddImage(w http.ResponseWriter, r *http.Request) {
	var in addImageReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	ref, err := registry.ParseReference(in.Reference)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "镜像引用无效: "+err.Error())
		return
	}
	img := &model.Image{
		Reference: ref.String(),
		Origin:    model.OriginWatch,
		LocalTag:  ref.Tag,
		Status:    model.StatusUnknown,
	}
	id, err := s.st.UpsertImage(img)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "写入监控项失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id, "reference": img.Reference})
}

func (s *Server) handleDeleteImage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	img, err := s.st.GetImage(id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusInternalServerError, "读取监控项失败: "+err.Error())
		return
	}
	// 「移除监控」是永久排除：先把容器名记进设置再删记录。
	// 顺序不能反 —— 先删记录再写设置，中间任何一步失败都会让下一轮巡检把它加回来，
	// 用户看到的是「点了没用」。纯远端监控项没有容器名，删掉就是全部。
	if img != nil && img.Origin == model.OriginContainer && strings.TrimSpace(img.ContainerName) != "" {
		set := s.LoadSettings()
		next, changed := addExcludedContainer(set.ExcludedContainers, img.ContainerName)
		if changed {
			set.ExcludedContainers = next
			if err := s.saveSettings(set); err != nil {
				writeErr(w, http.StatusInternalServerError, "保存排除名单失败: "+err.Error())
				return
			}
			s.applyScannerOptions(set)
		}
	}
	if err := s.st.DeleteImage(id); err != nil {
		writeErr(w, http.StatusInternalServerError, "删除失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"deleted": id})
}

// addExcludedContainer 把容器名加进排除名单。名字首尾空格要先规整 ——
// Docker 容器名不会带空格，但用户可能从日志里复制粘贴。
func addExcludedContainer(list []string, name string) ([]string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return list, false
	}
	for _, v := range list {
		if strings.TrimSpace(v) == name {
			return list, false
		}
	}
	return append(list, name), true
}

// removeExcludedContainer 从排除名单里移除一个容器名，返回新列表与是否动过。
func removeExcludedContainer(list []string, name string) ([]string, bool) {
	name = strings.TrimSpace(name)
	out := make([]string, 0, len(list))
	changed := false
	for _, v := range list {
		if strings.TrimSpace(v) == name {
			changed = true
			continue
		}
		out = append(out, v)
	}
	if !changed {
		return list, false
	}
	return out, true
}

type restoreContainerReq struct {
	Name string `json:"name"`
}

// handleRestoreContainer 把容器重新纳入监控。
//
// 只从排除名单里删名字，不在这里重建监控记录：下一轮巡检自然会按当前容器状态
// 重新登记。直接插一条空记录反而会带着 unknown 状态停在页面上，直到首次巡检。
func (s *Server) handleRestoreContainer(w http.ResponseWriter, r *http.Request) {
	var in restoreContainerReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	set := s.LoadSettings()
	next, changed := removeExcludedContainer(set.ExcludedContainers, in.Name)
	if !changed {
		writeOK(w, map[string]any{"restored": in.Name, "excluded_containers": set.ExcludedContainers})
		return
	}
	set.ExcludedContainers = next
	if err := s.saveSettings(set); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存设置失败: "+err.Error())
		return
	}
	s.applyScannerOptions(set)
	writeOK(w, map[string]any{"restored": strings.TrimSpace(in.Name), "excluded_containers": next})
}

type ignoreReq struct {
	Ignored bool `json:"ignored"`
}

func (s *Server) handleIgnoreImage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var in ignoreReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	if err := s.st.SetImageIgnored(id, in.Ignored); err != nil {
		writeErr(w, http.StatusInternalServerError, "更新失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id, "ignored": in.Ignored})
}

type modeReq struct {
	Mode     string `json:"mode"`     // auto / digest-only / pin-watch
	Override bool   `json:"override"` // 是否固定该模式（false 表示恢复自动判定）
}

func (s *Server) handleModeImage(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var in modeReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	mode := model.DetectMode(in.Mode)
	switch mode {
	case model.ModeAuto, model.ModeDigestOnly, model.ModePinWatch:
	default:
		writeErr(w, http.StatusBadRequest, "检测模式无效: "+in.Mode)
		return
	}
	if err := s.st.SetImageMode(id, mode, in.Override); err != nil {
		writeErr(w, http.StatusInternalServerError, "更新失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id, "mode": mode, "override": in.Override})
}

// handleListUpdateModes 返回所有容器的更新模式（包括「全部手动」的空表）。
func (s *Server) handleListUpdateModes(w http.ResponseWriter, r *http.Request) {
	targets, err := s.st.ListContainerTargets()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取更新模式失败: "+err.Error())
		return
	}
	// 必须转成带 json tag 的 model 结构：store 结构没有 tag，直接序列化会变成
	// 大写 Name/Mode，前端按小写读会拿到 undefined，下一轮轮询就把模式全冲回手动。
	out := make([]model.ContainerTarget, 0, len(targets))
	for _, t := range targets {
		out = append(out, model.ContainerTarget{
			NodeID: t.NodeID, Name: t.Name, Mode: model.UpdateMode(t.Mode),
		})
	}
	writeOK(w, map[string]any{"targets": out})
}

type updateModeReq struct {
	NodeID int64  `json:"node_id"` // 0 = 本机，>0 = 对应远程节点
	Mode   string `json:"mode"`
}

// handleContainerUpdateMode 单独设置一个容器的更新模式，不必整份设置保存。
func (s *Server) handleContainerUpdateMode(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeErr(w, http.StatusBadRequest, "容器名不能为空")
		return
	}
	var in updateModeReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	if in.NodeID < 0 {
		writeErr(w, http.StatusBadRequest, "节点编号无效")
		return
	}
	mode := model.UpdateMode(in.Mode)
	switch mode {
	case model.UpdateModeAuto, model.UpdateModeNotify:
	default:
		writeErr(w, http.StatusBadRequest, "更新模式无效，只能是 auto 或 notify")
		return
	}
	if err := s.st.SetContainerTargetForNode(in.NodeID, name, string(mode)); err != nil {
		writeErr(w, http.StatusInternalServerError, "更新失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"node_id": in.NodeID, "name": name, "mode": mode})
}

type pullImageReq struct {
	Reference string `json:"reference"`
}

// handlePullImage 重新拉取一个镜像，用于「没有容器在用」的镜像。
//
// 拉取可能持续好几分钟，所以建一条任务后立刻返回，进度去「更新历史」看，
// 而不是把 HTTP 连接挂在那里干等。
func (s *Server) handlePullImage(w http.ResponseWriter, r *http.Request) {
	var in pullImageReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	ref, err := registry.ParseReference(in.Reference)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "镜像引用无效: "+err.Error())
		return
	}
	key := ref.String()

	// 不再「忙就拒绝」：拉取会排队，等上一个更新结束后自动续跑。
	taskID, err := s.st.CreateTask(&model.Task{
		ImageRef:      key,
		ContainerName: key,
		Status:        model.TaskPending,
		TriggeredBy:   "web",
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "创建任务失败: "+err.Error())
		return
	}

	// 这里不能用 r.Context()：handler 一返回它就撤销了，后台任务会当场夭折。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		if err := s.up.Pull(ctx, updater.PullRequest{TaskID: taskID, ImageRef: key}); err != nil {
			s.log.Warn("拉取镜像失败", "ref", key, "err", err)
		}
	}()

	writeOK(w, map[string]any{"task_id": taskID, "reference": key})
}

type removeLocalImageItem struct {
	ID  string `json:"id"`  // 镜像 ID，用于判断是否被容器占用
	Ref string `json:"ref"` // 完整的 repo:tag，删除时优先用：只摘这一个 tag，不动同 ID 的其他引用
}

type removeLocalImagesReq struct {
	Items []removeLocalImageItem `json:"items"`
	Force bool                   `json:"force"` // 强制：允许删除仍被容器占用的镜像
}

type removeLocalImageResult struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// handleRemoveLocalImages 删除本机镜像，一次可以删多个。
//
// 删镜像是不可逆的（层被回收后只能重新拉），所以对「仍被容器占用」的镜像
// 一律拒绝，除非显式 force。特别注意：读不到容器列表时必须整体中止，
// 否则「判断不了谁在用」会退化成「全都删掉」，那是灾难。
func (s *Server) handleRemoveLocalImages(w http.ResponseWriter, r *http.Request) {
	var in removeLocalImagesReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	if len(in.Items) == 0 {
		writeErr(w, http.StatusBadRequest, "没有要删除的镜像")
		return
	}

	inUse := map[string]bool{}
	containers, cerr := s.dk.ListContainers(r.Context())
	if cerr != nil {
		writeErr(w, http.StatusInternalServerError, "读取容器列表失败，为免误删已中止："+cerr.Error())
		return
	}
	for _, c := range containers {
		if c.ImageID != "" {
			inUse[c.ImageID] = true
		}
	}

	results := make([]removeLocalImageResult, 0, len(in.Items))
	removed := 0
	for _, it := range in.Items {
		res := removeLocalImageResult{ID: it.ID}
		// 删除目标优先用完整的 repo:tag：同一个 image ID 挂着多个 tag 时，
		// 按 ID 删会被 Docker 以 409 "referenced in multiple repositories" 拒绝，
		// 按引用删则只摘掉这一个 tag，其他引用和镜像层都不动。
		// 悬空镜像没有 tag，只能退回按 ID 删。
		target := it.Ref
		if target == "" {
			target = it.ID
		}
		switch {
		case target == "":
			res.Error = "镜像引用为空"
		case inUse[it.ID] && !in.Force:
			// 这些镜像在容器列表里还能看到，用户应该去那边处理。
			// 占用判断按 image ID：容器用的是哪份层，跟挂了几个 tag 无关。
			res.Error = "仍被容器使用，已跳过"
		default:
			if err := s.dk.RemoveImage(r.Context(), target, in.Force); err != nil {
				res.Error = err.Error()
				break
			}
			// 只删被摘掉的那条引用对应的监控记录：同 ID 的其他 tag 还在，
			// 它们的记录要留着，否则页面上下一次巡检又对不上。
			var derr error
			if it.Ref != "" {
				derr = s.st.DeleteImageByReference(it.Ref)
			} else {
				derr = s.st.DeleteImageByImageID(it.ID)
			}
			if derr != nil {
				s.log.Warn("删除镜像记录失败", "id", it.ID, "ref", it.Ref, "err", derr)
			}
			res.OK = true
			removed++
		}
		results = append(results, res)
	}

	writeOK(w, map[string]any{"results": results, "removed": removed, "total": len(results)})
}

// handleScan 触发一次扫描。?force=1 为强制扫描（忽略去重，重新广播）。
func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	if s.sc.Busy() {
		writeJSON(w, http.StatusOK, map[string]any{"result": "scan already running"})
		return
	}
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	sc, err := s.sc.Scan(r.Context(), force)
	if err != nil {
		if errors.Is(err, scanner.ErrScanRunning) {
			writeJSON(w, http.StatusOK, map[string]any{"result": "scan already running"})
			return
		}
		writeErr(w, http.StatusInternalServerError, "扫描失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "done", "scan": sc})
}

func (s *Server) handleScans(w http.ResponseWriter, r *http.Request) {
	items, err := s.st.ListScans(20)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取扫描历史失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"items": items})
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	unreadOnly := r.URL.Query().Get("unread") == "1"
	items, err := s.st.ListNotifications(unreadOnly, 200)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取通知失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"items": items, "total": len(items)})
}

func (s *Server) handleReadNotification(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.st.MarkNotificationRead(id, true); err != nil {
		writeErr(w, http.StatusInternalServerError, "标记失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id})
}

// handleNotificationUpdate 在网页上对一条提醒执行更新。
//
// 前端对「待处理」和「更新中」两种状态都会给按钮，真正的判定在
// notify.ApplyUpdate 里：还在跑就原样回绝，不会平白再起一个。
func (s *Server) handleNotificationUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	n, err := s.st.GetNotification(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "通知不存在")
		return
	}
	msg, err := s.nt.ApplyUpdate(n)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id, "message": msg})
}

// handleDeleteNotification 删除一条通知。
func (s *Server) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.st.DeleteNotification(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "通知不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "删除失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"id": id})
}

func (s *Server) handleReadAll(w http.ResponseWriter, r *http.Request) {
	if err := s.st.MarkAllRead(); err != nil {
		writeErr(w, http.StatusInternalServerError, "标记失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "ok"})
}

func (s *Server) handleClearRead(w http.ResponseWriter, r *http.Request) {
	n, err := s.st.DeleteReadNotifications()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "清理失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"deleted": n})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	items, err := s.st.ListTasks(100)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取更新历史失败: "+err.Error())
		return
	}
	writeOK(w, map[string]any{"items": items})
}

func (s *Server) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	t, err := s.st.GetTask(id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "任务不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "读取任务失败: "+err.Error())
		return
	}
	writeOK(w, t)
}

type manualUpdateReq struct {
	NotificationID int64 `json:"notification_id"`
	ImageID        int64 `json:"image_id"`
}

// handleManualUpdate 从页面手动触发更新（与飞书按钮等价）。
func (s *Server) handleManualUpdate(w http.ResponseWriter, r *http.Request) {
	var in manualUpdateReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}

	var n *model.Notification
	switch {
	case in.NotificationID > 0:
		got, err := s.st.GetNotification(in.NotificationID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "通知记录不存在")
			return
		}
		n = got
	case in.ImageID > 0:
		img, err := s.st.GetImage(in.ImageID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "监控项不存在")
			return
		}
		// 从监控项直接发起更新（页面上「立即更新」按钮）。
		// LatestTag 非空即代表这是「发现更高版本 tag」的场景，
		// 据此标记 Kind，后续取目标引用与实际拉取的镜像都靠它。
		kind := model.NotifNewVersion
		if img.LatestTag != "" && img.LatestTag != img.LocalTag {
			kind = model.NotifNewTag
		}
		n = &model.Notification{
			ImageRef:      img.Reference,
			ContainerID:   img.ContainerID,
			ContainerName: img.ContainerName,
			Kind:          kind,
			LocalTag:      img.LocalTag,
			LatestTag:     img.LatestTag,
			LocalSummary:  "",
			RemoteSummary: "",
		}
	default:
		writeErr(w, http.StatusBadRequest, "需要提供 notification_id 或 image_id")
		return
	}

	taskID, err := s.nt.TriggerUpdate(n, "web")
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeOK(w, map[string]any{"task_id": taskID})
}

// handleSelfCheck 返回上一次自检的结果（缓存，不打网络）。
func (s *Server) handleSelfCheck(w http.ResponseWriter, r *http.Request) {
	if s.self == nil {
		writeOK(w, map[string]any{"current": "dev"})
		return
	}
	writeOK(w, s.self.State())
}

// handleSelfCheckRun 立刻查一次。
//
// 只在用户主动点「检查更新」时走到这里，所以请求本身要等网络 ——
// 直连不通时要依次试几个公共加速，最坏 30 多秒，所以留 40 秒上限；
// 超时就当这次没查到，不让页面一直转圈。
func (s *Server) handleSelfCheckRun(w http.ResponseWriter, r *http.Request) {
	if s.self == nil {
		writeErr(w, http.StatusServiceUnavailable, "自检未启用")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	writeOK(w, s.self.Check(ctx, true))
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeOK(w, s.LoadSettings())
}

// handlePutSettings 保存运行时设置并即时生效。
func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request) {
	var in model.Settings
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	if in.ScanInterval < 0 {
		writeErr(w, http.StatusBadRequest, "扫描间隔不能为负")
		return
	}
	if in.ScanInterval > 0 && in.ScanInterval < 30 {
		writeErr(w, http.StatusBadRequest, "扫描间隔最小为 30 秒")
		return
	}
	if in.HealthCheckWait < 0 || in.HealthCheckWait > 600 {
		writeErr(w, http.StatusBadRequest, "健康检查等待时间需在 0-600 秒之间")
		return
	}
	// 先把自检的两个连接参数规整好再落库：用户填 github.1day.vip 是常事，
	// 存原样的话页面上永远显示半截，看不出到底生效没有。
	in.SelfCheckMirror = selfcheck.NormalizeMirror(in.SelfCheckMirror)
	in.SelfCheckProxy = strings.TrimSpace(in.SelfCheckProxy)

	// 推送令牌由「生成 / 撤销」两个接口单独管理，设置页保存别的字段时不会带上它；
	// 空值直接落库等于把令牌抹掉，所有调用方一起失效，且页面不会给任何提示。
	before := s.LoadSettings()
	if in.PushToken == "" {
		in.PushToken = before.PushToken
	}
	// 访问密码不允许留空关闭登录：本应用挂载了 docker.sock，
	// 无密码等于把宿主机最高权限敞开，飞牛应用审核也要求默认启用。
	// 留空表示「不修改」，真要换密码就填新值。
	if strings.TrimSpace(in.AdminPassword) == "" {
		in.AdminPassword = before.AdminPassword
	}
	// 老客户端或脚本 PUT 设置时不会带排除名单，按 nil 落库等于把用户
	// 已经排除的容器全部放回来。缺失即保留，显式空数组才是真的清空。
	if in.ExcludedContainers == nil {
		in.ExcludedContainers = before.ExcludedContainers
	}
	if err := s.saveSettings(in); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存设置失败: "+err.Error())
		return
	}
	s.ApplySettings(in)
	// 加速地址真的变了才推给在线节点：不然用户每次保存别的设置，
	// 日志里都多一行「已下发加速地址」，看不出哪次是真的改了。
	// 推失败也不报错 —— 节点会在下次握手时从回执里拿到同一份配置。
	if s.hub != nil && mirrorPlanChanged(before, s.LoadSettings()) {
		s.hub.BroadcastConfig()
	}
	writeOK(w, s.LoadSettings())
}

type setupReq struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

// handleSetup 首启设置访问账号和密码。
//
// 没设密码时管理接口全被 withAuth 挡住，不能走 PUT /api/settings，
// 所以单独开这个口子，且只在尚未设置时可用 —— 已设置后返回 409，
// 不能让任何人通过它把已有密码覆盖掉。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.AuthEnabled() {
		writeErr(w, http.StatusConflict, "访问账号和密码已设置")
		return
	}
	var in setupReq
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}
	user := strings.TrimSpace(in.User)
	if user == "" {
		user = "admin"
	}
	if len(in.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	settings := s.LoadSettings()
	settings.AdminUser = user
	settings.AdminPassword = in.Password
	if err := s.saveSettings(settings); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}
	// 只更新凭据，不顺带 ApplySettings —— 此时其它组件还是启动时的默认值。
	s.setAuth(user, in.Password)
	writeOK(w, map[string]any{"user": user, "setup_required": false})
}

// mirrorPlanChanged 判断这次保存有没有动到「节点该用哪个加速源」。
//
// 只看两项：跳过下发的开关、以及加速地址本身。别的字段改了不该触发下发，
// 那会让日志与节点侧的应用记录都变得没法读。
func mirrorPlanChanged(before, after model.Settings) bool {
	followOf := func(st model.Settings) bool {
		return st.NodeMirrorFollow == nil || *st.NodeMirrorFollow
	}
	return followOf(before) != followOf(after) ||
		strings.TrimSpace(before.RegistryMirror) != strings.TrimSpace(after.RegistryMirror)
}

// ---- 外部推送接口 ----

// pushTokenBytes 令牌的随机字节数。16 字节（32 个 hex 字符）足够：
// 猜中概率可以忽略，复制粘贴也不至于长到让人手抄出错。
const pushTokenBytes = 16

// newPushToken 生成一个新的推送令牌。
//
// 必须用 crypto/rand 而不是 math/rand：这个值一旦可预测，
// 任何能访问端口的人都能往用户的通知群里发消息。
func newPushToken() (string, error) {
	buf := make([]byte, pushTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// handleRotatePushToken 生成或重置推送令牌，旧令牌立即失效。
func (s *Server) handleRotatePushToken(w http.ResponseWriter, r *http.Request) {
	tok, err := newPushToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "生成令牌失败: "+err.Error())
		return
	}
	cfg := s.LoadSettings()
	cfg.PushToken = tok
	if err := s.saveSettings(cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存令牌失败: "+err.Error())
		return
	}
	s.log.Info("推送令牌已生成")
	writeOK(w, map[string]any{"push_token": tok})
}

// handleRevokePushToken 撤销令牌。之后 POST /api/push 一律返回 403。
func (s *Server) handleRevokePushToken(w http.ResponseWriter, r *http.Request) {
	cfg := s.LoadSettings()
	cfg.PushToken = ""
	if err := s.saveSettings(cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, "撤销令牌失败: "+err.Error())
		return
	}
	s.log.Info("推送令牌已撤销")
	writeOK(w, map[string]any{"push_token": ""})
}

// pushIn 外部推送的请求体。
type pushIn struct {
	Title   string `json:"title"`
	Body    string `json:"body"`
	Channel string `json:"channel"`
}

// matchPushToken 判断这次请求带的令牌对不对。
//
// want 为空表示接口没启用 —— 这种时候一律不放行，不能因为「两边都空」
// 就算匹配：令牌没生成时进来的任何调用都不该被当成合法。
func matchPushToken(r *http.Request, want string) bool {
	if want == "" {
		return false
	}
	got := strings.TrimSpace(r.Header.Get("X-Push-Token"))
	if got == "" {
		// 也认 Authorization: Bearer，多数语言的 HTTP 客户端默认只给这个。
		if b := strings.TrimSpace(r.Header.Get("Authorization")); len(b) > 7 && strings.EqualFold(b[:7], "bearer ") {
			got = strings.TrimSpace(b[7:])
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// handlePush 给本机其它应用用：把一条消息推到已配好的通知渠道。
//
// 鉴权走独立的 X-Push-Token，不是网页那套 Basic Auth —— 调用方是别的程序，
// 不该被逼着保管管理员口令；令牌泄了也能单独换掉，不必连口令一起改。
func (s *Server) handlePush(w http.ResponseWriter, r *http.Request) {
	cfg := s.LoadSettings()
	if cfg.PushToken == "" {
		writeErr(w, http.StatusForbidden, "推送接口未启用：请先在设置页生成推送令牌")
		return
	}
	if !matchPushToken(r, cfg.PushToken) {
		writeErr(w, http.StatusUnauthorized, "推送令牌无效")
		return
	}

	// 这个口子只传一两段文字，用不着更大的体积。
	// 这里不走 decodeBody：那个函数开了 DisallowUnknownFields，
	// 调用方多带一个字段（时间戳、主机名之类）就会被判「格式错误」。
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	var in pushIn
	if err := dec.Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
		return
	}

	title := strings.TrimSpace(in.Title)
	body := strings.TrimSpace(in.Body)
	if title == "" && body == "" {
		writeErr(w, http.StatusBadRequest, "title 与 body 至少填一个")
		return
	}
	if len([]rune(title)) > 200 {
		writeErr(w, http.StatusBadRequest, "title 最多 200 字")
		return
	}
	if len(body) > 8192 {
		writeErr(w, http.StatusBadRequest, "body 最多 8192 字节")
		return
	}

	results, err := s.nt.Push(r.Context(), notify.PushRequest{
		Title: title, Body: body, Channel: in.Channel,
	})
	if results == nil {
		results = []notify.PushResult{}
	}
	if err != nil {
		// 渠道选错了是调用方能改的事（400）；选对了但一条都没发出去才是上游故障（502）。
		// 一律回 502 会让人往「服务挂了」的方向查，实际只是自己渠道名写错了。
		code := http.StatusBadGateway
		var tErr *notify.PushTargetError
		if errors.As(err, &tErr) {
			code = http.StatusBadRequest
		}
		// 带上逐渠道结果：调用方要能分清「渠道没配好」和「配好了但发失败」。
		writeJSON(w, code, map[string]any{
			"ok": false, "error": err.Error(), "sent": results,
		})
		return
	}
	writeOK(w, map[string]any{"ok": true, "sent": results})
}

func (s *Server) handleFeishuTest(w http.ResponseWriter, r *http.Request) {
	if err := s.nt.SendTestCard(r.Context()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "sent"})
}

// handleFeishuStatus 汇报飞书链路状态。
//
// 「卡片发得出去」与「按钮点得动」是两条独立链路，只发一张卡片证明不了后者。
// 这里把「最近一次按钮回调的时间」暴露给设置页，让验证从「去群里看看」变成
// 一个有确定结论的等待过程。
func (s *Server) handleFeishuStatus(w http.ResponseWriter, r *http.Request) {
	at, action, lastCh, count := s.nt.CallbackState()
	resp := map[string]any{
		"configured":     s.nt.Feishu().Configured(),
		"long_conn":      s.nt.LongConnRunning(),
		"callback_count": count,
		"last_action":    action,
		// 回调计数是全局的（两个渠道共用一个计数器），设置页靠 last_channel
		// 判断「刚到的这次回调是不是本渠道的」，否则在飞书里点了按钮
		// 会把 Telegram 的等待判成成功。
		"last_channel": string(lastCh),
		"channel":      string(s.nt.EffectiveChannel()),
	}
	if !at.IsZero() {
		resp["last_callback_at"] = at.Format(time.RFC3339)
	}
	writeOK(w, resp)
}

func (s *Server) handleTelegramTest(w http.ResponseWriter, r *http.Request) {
	if err := s.nt.SendTestTelegram(r.Context()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "sent"})
}

// handleTelegramCheck 只验「连不连得上 + Token 对不对」，不要求 chat_id。
//
// 用户最常见的卡点是压根连不上 api.telegram.org，而「发送测试消息」必须先有
// chat_id，于是报的是「尚未配置接收会话」—— 真正的网络问题被挡在后面，
// 人就在「读不到会话」和「没配会话」之间打转。这个接口只跑 getMe，
// 一次把网络、代理、Token 三件事说清楚。
//
// 请求体可以带 token / api_base / proxy 覆盖已保存的值：刚填完代理还没保存时
// 也能先试通，省掉「保存 → 回来看 → 再改」的来回。
func (s *Server) handleTelegramCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token   string `json:"telegram_bot_token"`
		APIBase string `json:"telegram_api_base"`
		Proxy   string `json:"telegram_proxy"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&in)

	cfg := telegram.Config{
		Token:   firstNonEmpty(in.Token, s.nt.Telegram().Token()),
		APIBase: firstNonEmpty(in.APIBase, s.nt.Telegram().APIBase()),
		Proxy:   firstNonEmpty(in.Proxy, s.nt.Telegram().Proxy()),
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	name, err := telegram.New(cfg).GetMe(ctx)
	if err != nil {
		writeOK(w, map[string]any{
			"ok":      false,
			"error":   err.Error(),
			"apiBase": cfg.APIBase,
			"proxy":   cfg.Proxy,
		})
		return
	}
	writeOK(w, map[string]any{
		"ok":       true,
		"username": name,
		"apiBase":  cfg.APIBase,
		"proxy":    cfg.Proxy,
	})
}

// firstNonEmpty 取第一个非空值。空串在这里的含义是「没覆盖」，
// 不能拿它去盖掉已保存的配置 —— 那样用户留空的字段会被当成显式的空。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// handleTelegramStatus 汇报 Telegram 链路状态。
//
// chats 是「这个 bot 最近在哪些会话里收到过消息」。Telegram 的 chat_id
// 只能靠 bot 收到一条消息才知道，让用户自己去翻 getUpdates 的 JSON 太劝退，
// 直接把候选列出来点一下就能填。
func (s *Server) handleTelegramStatus(w http.ResponseWriter, r *http.Request) {
	at, action, ch, count := s.nt.CallbackState()
	resp := map[string]any{
		"configured": s.nt.Telegram().Configured(),
		"polling":    s.nt.TelegramPolling(),
		"chat_id":    s.nt.Telegram().DefaultChatID(),
		"chats":      s.nt.TelegramChats(),
		"last_error": s.nt.TelegramLastError(),
		// api_base / proxy 一起返回：「读不到会话」时用户看不出服务到底在拿哪个
		// 地址、走不走代理，把这两项摊开就能一眼判断是不是网络路径的问题。
		"api_base":       s.nt.Telegram().APIBase(),
		"proxy":          s.nt.Telegram().Proxy(),
		"callback_count": count,
		"last_action":    action,
		"last_channel":   string(ch),
		"channel":        string(s.nt.EffectiveChannel()),
	}
	if !at.IsZero() {
		resp["last_callback_at"] = at.Format(time.RFC3339)
	}
	writeOK(w, resp)
}

func (s *Server) handleDingTalkTest(w http.ResponseWriter, r *http.Request) {
	if err := s.nt.SendTestDingTalk(r.Context()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "sent"})
}

// handleDingTalkCheck 只验「凭据对不对、这台机器能不能连上钉钉」。
//
// 与 Telegram 的检测同一个用意：「发送测试卡片」必须先有模板与会话才跑得起来，
// 真正的病因（Client Secret 抄错、出网不通）会被挡在后面，
// 报出来的却是「还缺卡片模板」—— 人就跑去折腾模板了。
// 这里只跑一次 accessToken，把凭据与出网两件事一次说清。
//
// 请求体可以带覆盖值：刚改完还没保存时也能先试通，省掉「保存→回来看→再改」。
func (s *Server) handleDingTalkCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID     string `json:"dingtalk_client_id"`
		ClientSecret string `json:"dingtalk_client_secret"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&in)

	cfg := s.nt.DingTalk().Config()
	if in.ClientID != "" {
		cfg.ClientID = in.ClientID
	}
	if in.ClientSecret != "" {
		cfg.ClientSecret = in.ClientSecret
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	if err := dingtalk.New(cfg).Check(ctx); err != nil {
		writeOK(w, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeOK(w, map[string]any{"ok": true, "apiBase": cfg.APIBase})
}

func (s *Server) handleDingTalkStatus(w http.ResponseWriter, r *http.Request) {
	at, action, ch, count := s.nt.CallbackState()
	dg := s.nt.DingTalk()
	resp := map[string]any{
		"configured":       dg.Configured(),
		"stream":           s.nt.DingTalkStreamRunning(),
		"conversation_id":  dg.ConversationID(),
		"card_template_id": dg.CardTemplateID(),
		// 缺哪几项单独列出来：设置页据此告诉用户「还差什么」，
		// 而不是笼统地说一句「未配置」。
		"missing":        dg.MissingForSend(),
		"chats":          s.nt.DingTalkChats(),
		"last_error":     s.nt.DingTalkLastError(),
		"callback_count": count,
		"last_action":    action,
		"last_channel":   string(ch),
	}
	if !at.IsZero() {
		resp["last_callback_at"] = at.Format(time.RFC3339)
	}
	writeOK(w, resp)
}

func (s *Server) handleWeComTest(w http.ResponseWriter, r *http.Request) {
	if err := s.nt.SendTestWeCom(r.Context()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeOK(w, map[string]any{"result": "sent"})
}

// handleWeComStatus 长连接状态与会话列表。
//
// 企业微信没有独立的「检测连通性」接口：认证就是建立长连接本身，
// 所以这个接口同时承担两件事 —— 告诉设置页连上没有，以及缺哪几项。
func (s *Server) handleWeComStatus(w http.ResponseWriter, r *http.Request) {
	at, action, ch, count := s.nt.CallbackState()
	wc := s.nt.WeCom()

	resp := map[string]any{
		"configured":     wc.Configured(),
		"ready":          wc.Ready(),
		"running":        s.nt.WeComRunning(),
		"chat_id":        wc.ChatID(),
		"missing":        wc.MissingForSend(),
		"chats":          s.nt.WeComChats(),
		"last_error":     s.nt.WeComLastError(),
		"last_action":    action,
		"last_channel":   string(ch),
		"callback_count": count,
	}
	if !at.IsZero() {
		resp["last_callback_at"] = at.Format(time.RFC3339)
	}
	writeOK(w, resp)
}

type registryTestReq struct {
	Reference string `json:"reference"`
} // handleRegistryTest 逐个探测注册表与各加速源的连通情况。// 镜像列表里全是「未知」时，用户只看到三个字，无从下手。
// 这个接口把「直连通不通、加速站通不通、tag 到底在不在」逐条摆出来，
// 让排查从「猜」变成「看」。
func (s *Server) handleRegistryTest(w http.ResponseWriter, r *http.Request) {
	var in registryTestReq
	if r.ContentLength > 0 {
		if err := decodeBody(r, &in); err != nil {
			writeErr(w, http.StatusBadRequest, "请求体格式错误: "+err.Error())
			return
		}
	}

	// 不填就用一个极小的官方镜像当探针，它几乎不会从任何加速站的下架名单里消失
	raw := strings.TrimSpace(in.Reference)
	if raw == "" {
		raw = "hello-world:latest"
	}
	ref, err := registry.ParseReference(raw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "镜像引用无效: "+err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	writeOK(w, map[string]any{
		"reference":      ref.String(),
		"registry":       ref.Registry,
		"docker_hub":     registry.IsDockerHub(ref.Registry),
		"mirrors":        s.reg.Mirrors(),
		"results":        s.reg.Probe(ctx, ref),
		"daemon_mirrors": s.daemonRegistryMirrors(ctx),
	})
}

// daemonRegistryMirrors 读取 Docker 守护进程自己配置的加速器。
//
// 飞牛上的 Docker 能正常拉镜像，往往是因为 daemon.json 里早就配了
// registry-mirrors；而本服务查 digest 走的是自己发起的 HTTP 请求，
// 不会自动继承那份配置，于是出现「镜像拉得动、检测全未知」的怪象。
// 把这份配置读出来，既能在诊断里显示，也能在设置页一键填进去。
func (s *Server) daemonRegistryMirrors(ctx context.Context) []string {
	if s.dk == nil {
		return nil
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	mirrors, err := s.dk.RegistryMirrors(tctx)
	if err != nil {
		return nil
	}
	return registry.ParseMirrors(strings.Join(mirrors, ","))
}

// ---- 设置读写 ----

const settingsKey = "runtime"

// LoadSettings 读取运行时设置，缺省回落到环境变量提供的初值。
func (s *Server) LoadSettings() model.Settings {
	authUser, authPass := s.auth()
	out := model.Settings{
		ScanInterval:      int(s.cfg.ScanInterval / time.Second),
		AutoUpdate:        s.cfg.AutoUpdateEnabled,
		RequireConfirm:    s.cfg.RequireConfirm,
		RollbackOnFailure: s.cfg.RollbackOnFailure,
		KeepOldContainer:  s.cfg.KeepOldContainer,
		HealthCheckWait:   int(s.cfg.HealthCheckWait / time.Second),
		RegistryMirror:    s.cfg.RegistryMirror,
		RegistryInsecure:  s.cfg.RegistryInsecure,
		NotifyChannel:     s.cfg.NotifyChannel,
		FeishuAppID:       s.cfg.FeishuAppID,
		FeishuAppSecret:   s.cfg.FeishuAppSecret,
		FeishuChatID:      s.cfg.FeishuChatID,
		TelegramBotToken:  s.cfg.TelegramBotToken,
		TelegramChatID:    s.cfg.TelegramChatID,
		TelegramAPIBase:   s.cfg.TelegramAPIBase,
		TelegramProxy:     s.cfg.TelegramProxy,

		DingTalkClientID:       s.cfg.DingTalkClientID,
		DingTalkClientSecret:   s.cfg.DingTalkClientSecret,
		DingTalkCardTemplateID: s.cfg.DingTalkCardTemplateID,
		DingTalkConversationID: s.cfg.DingTalkConversationID,

		WeComBotID:  s.cfg.WeComBotID,
		WeComSecret: s.cfg.WeComSecret,
		WeComChatID: s.cfg.WeComChatID,

		AdminUser:     authUser,
		AdminPassword: authPass,

		// 默认开着：老库升级上来没有这个字段，unmarshal 不会覆盖它；
		// 反过来若默认关闭，用户永远等不到第一次更新提示。
		CheckUpdates: true,

		// 代理与加速前缀默认留空 —— 留空就是直连，和这一版之前的行为一致。
		// 国内机器连不上 GitHub 时由用户在设置页自己填，不预置任何第三方地址。

		// 自动更新通知策略默认「每次通知」：老库没有这个字段，
		// 当成不通知会让用户升级后不知道容器已经被自动重建过。
		AutoNotifyPolicy: model.AutoNotifyAlways,
		AutoNotifyTime:   model.AutoNotifyTimeDefault,
	}
	raw, ok, err := s.st.GetSetting(settingsKey)
	if err == nil && ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}

	// 开关字段是后加的，老库里没有。缺失时按「凭据齐不齐」推导 ——
	// 若一律当成关闭，用户升级到这一版会在毫无提示的情况下收不到任何提醒。
	feOn := enabledOrDefault(out.FeishuEnabled, feishuReady(out))
	tgOn := enabledOrDefault(out.TelegramEnabled, out.TelegramBotToken != "" && out.TelegramChatID != "")
	dtOn := enabledOrDefault(out.DingTalkEnabled, dingtalkReady(out))
	wcOn := enabledOrDefault(out.WeComEnabled, wecomReady(out))
	out.FeishuEnabled, out.TelegramEnabled, out.DingTalkEnabled = &feOn, &tgOn, &dtOn
	out.WeComEnabled = &wcOn

	// 自动升级默认开：远程节点装好之后，用户的诉求就是「别再让我去目标机
	// 跑命令」。老库里没有这个字段，缺失即开启；不想要可以在设置页关掉。
	if out.AgentAutoUpgrade == nil {
		on := true
		out.AgentAutoUpgrade = &on
	}

	// 1.12.0 的两个新开关也默认开，理由同上：老库没有这两个字段，
	// 当成关闭就等于用户升级后功能莫名不存在。
	if out.NodeMirrorFollow == nil {
		on := true
		out.NodeMirrorFollow = &on
	}
	if out.NodeOfflineAlert == nil {
		on := true
		out.NodeOfflineAlert = &on
	}
	if out.NodeOfflineAfter <= 0 {
		out.NodeOfflineAfter = defaultOfflineAfterMin
	}
	// 阈值给一个下限：填 5 秒等于每轮心跳抖一下都报，那不是告警是噪声。
	if out.NodeOfflineAfter < minOfflineAfterMin {
		out.NodeOfflineAfter = minOfflineAfterMin
	}

	// 「升级后清理旧镜像」同样默认开：它和「更新成功后删除旧容器」是同一层级的
	// 收尾动作，而删镜像的安全判定做在那一步里（确认成功 + 没有任何容器引用才删）。
	// 老库没有这个字段，当成关闭就等于用户升级后这个功能莫名不存在。
	if out.PruneOldImage == nil {
		on := true
		out.PruneOldImage = &on
	}

	// 策略字段是后加的：老库解出来是空串，非法值（手改库或旧版本残留）
	// 一律按「每次通知」处理，不能因为一个陌生值就把更新结果全静默掉。
	if out.AutoNotifyPolicy != model.AutoNotifyAlways &&
		out.AutoNotifyPolicy != model.AutoNotifyNever &&
		out.AutoNotifyPolicy != model.AutoNotifyDaily {
		out.AutoNotifyPolicy = model.AutoNotifyAlways
	}
	// 汇总时刻同理：老库空值给 09:00，乱值也别让调度器拿到解析不出的时间。
	out.AutoNotifyTime = model.NormalizeAutoNotifyTime(out.AutoNotifyTime)
	// 容器目标不在 settings JSON 里，单独一张表（节点快照会覆盖 images），
	// 这里读出来一并返回，页面一次 GET 就能拿到全部状态。
	if targets, err := s.st.ListContainerTargets(); err == nil {
		out.ContainerTargets = make([]model.ContainerTarget, 0, len(targets))
		for _, t := range targets {
			if t.NodeID != 0 {
				continue // 节点目标由节点页独立维护，不混进设置页的本机清单
			}
			out.ContainerTargets = append(out.ContainerTargets, model.ContainerTarget{
				Name: t.Name,
				Mode: model.UpdateMode(t.Mode),
			})
		}
	}

	return out
}

// AgentAutoUpgrade 节点 Agent 是否自动跟随 Hub 升级。
//
// 单独开一个方法给节点通道用：那边只需要这一个开关，不该把整份设置
// （含飞书凭据、登录口令）传出去。
func (s *Server) AgentAutoUpgrade() bool {
	v := s.LoadSettings().AgentAutoUpgrade
	return v == nil || *v
}

// PruneOldImage 重建成功后是否删掉被替换下来的旧镜像。
//
// 同样单独开一个：Hub 下发远端更新指令时要把它带下去（重建在 Agent 上执行），
// 而那边不该看到设置页里的任何凭据。默认开，与 LoadSettings 的兜底一致。
func (s *Server) PruneOldImage() bool {
	v := s.LoadSettings().PruneOldImage
	return v == nil || *v
}

// 失联告警的时间参数，单位分钟。
//
// 默认 10 分钟：Agent 自动升级要停容器重建，全程约 1 分钟；家里网络抖动
// 通常几十秒。短于这个值就会把计划内的重启当成故障报出来，
// 长于它则真正关机了要等很久才知道。
const (
	defaultOfflineAfterMin = 10
	minOfflineAfterMin     = 2
)

// NodeMirrors 返回该下发给节点的加速地址，三态见 hubproto.HelloOK.Mirrors。
//
// 开关关着 → nil（一个字节都不发，节点完全按自己的配置走）。
// 开关开着 → 一律发一份：填了就发填的，留空就发空列表让节点回到自己的配置。
// 这里刻意不把 Hub 的「守护进程兜底 / 内置默认」传下去 —— 那是这台机器的
// 结论，换个机房就不成立了。
func (s *Server) NodeMirrors() *[]string {
	set := s.LoadSettings()
	if set.NodeMirrorFollow != nil && !*set.NodeMirrorFollow {
		return nil
	}
	list := registry.ParseMirrors(set.RegistryMirror)
	if list == nil {
		list = []string{}
	}
	return &list
}

// NodeOfflineAlert 返回「要不要报警」与「失联多久算数」。
func (s *Server) NodeOfflineAlert() (bool, time.Duration) {
	set := s.LoadSettings()
	on := set.NodeOfflineAlert == nil || *set.NodeOfflineAlert
	mins := set.NodeOfflineAfter
	if mins < minOfflineAfterMin {
		mins = minOfflineAfterMin
	}
	return on, time.Duration(mins) * time.Minute
}

// enabledOrDefault 开关没设置过时按「这个渠道配齐了没有」推导。
func enabledOrDefault(v *bool, configured bool) bool {
	if v != nil {
		return *v
	}
	return configured
}

func feishuReady(s model.Settings) bool {
	return s.FeishuAppID != "" && s.FeishuAppSecret != "" && s.FeishuChatID != ""
}

func dingtalkReady(s model.Settings) bool {
	return s.DingTalkClientID != "" && s.DingTalkClientSecret != "" &&
		s.DingTalkCardTemplateID != "" && s.DingTalkConversationID != ""
}

func wecomReady(s model.Settings) bool {
	return s.WeComBotID != "" && s.WeComSecret != "" && s.WeComChatID != ""
}

func (s *Server) saveSettings(in model.Settings) error {
	// 容器目标单独一张表：不塞进 settings JSON，避免和别处写设置时互相覆盖。
	// 传进来的 targets 为 nil 时表示「这次没带这个字段」（老客户端 PUT），
	// 不能当成清空 —— 那会把用户设好的自动更新目标全抹掉。
	if in.ContainerTargets != nil {
		targets := make([]store.ContainerTarget, 0, len(in.ContainerTargets))
		for _, t := range in.ContainerTargets {
			targets = append(targets, store.ContainerTarget{
				NodeID: t.NodeID, Name: t.Name, Mode: string(t.Mode),
			})
		}
		if err := s.st.ReplaceContainerTargets(targets); err != nil {
			return err
		}
		in.ContainerTargets = nil // JSON 里不重复存一份
	} else {
		// 保持 JSON 干净：老库里可能存过一份，这里统一不写。
		in.ContainerTargets = nil
	}
	buf, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return s.st.SetSetting(settingsKey, string(buf))
}

// applyScannerOptions 只重设巡检配置，不动通知、更新器等其它组件。
//
// 「移除监控」需要立刻让巡检停手，但不能顺带把用户刚改到一半的渠道开关、
// 更新开关重新下发一遍 —— 那会覆盖掉还没保存的表单状态。
func (s *Server) applyScannerOptions(in model.Settings) {
	s.sc.SetOptions(scanner.Options{
		ExtraWatch:          s.cfg.Watch,
		ExcludeContainers:   nil,
		PermanentlyExcluded: append([]string(nil), in.ExcludedContainers...),
		SelfContainer:       s.cfg.SelfContainer,
		SelfContainerID:     s.cfg.SelfContainerID,
		Concurrency:         4,
	})
}

// ApplySettings 把设置推送到各组件，无需重启即可生效。
func (s *Server) ApplySettings(in model.Settings) {
	s.applyScannerOptions(in)
	// 设置页留空时沿用 Docker 守护进程里配好的加速器：
	// 那台机器既然拉得动镜像，多半就是靠它，没道理让本服务反着来。
	mirrorText := in.RegistryMirror
	if strings.TrimSpace(mirrorText) == "" {
		mirrorText = s.cfg.RegistryMirror
	}
	mirrors := registry.ParseMirrors(mirrorText)
	s.up.SetOptions(updater.Options{
		PullTimeout:       s.cfg.PullTimeout,
		PullMirrorTimeout: s.cfg.PullMirrorTimeout,
		Mirrors:           mirrors,
		StopTimeoutSec:    30,
		HealthCheckWait:   time.Duration(in.HealthCheckWait) * time.Second,
		RollbackOnFailure: in.RollbackOnFailure,
		KeepOldContainer:  in.KeepOldContainer,
		PruneOldImage:     in.PruneOldImage == nil || *in.PruneOldImage,
		SelfContainer:     s.cfg.SelfContainer,
		SelfContainerID:   s.cfg.SelfContainerID,
	})
	// 注册表加速也必须在这里下发：早先只把它交给启动时的环境变量，
	// 于是用户在设置页填的加速地址保存后毫无作用，检测照样全是「未知」。
	if s.reg != nil {
		s.reg.SetOptions(registry.Options{
			Mirrors:  mirrors,
			Insecure: in.RegistryInsecure,
			Auth:     s.cfg.RegistryAuth,
		})
	}
	// 自检怎么连 GitHub 也在这里下发：用户填完代理点保存，
	// 下一次「检查更新」就该走代理，而不是等应用重启。
	if s.self != nil {
		s.self.Configure(selfcheck.Options{
			Proxy:  in.SelfCheckProxy,
			Mirror: in.SelfCheckMirror,
		})
	}
	// 访问密码可以在页面里改：留空即关闭登录，保存后下一个请求就按新凭据校验。
	s.setAuth(in.AdminUser, in.AdminPassword)
	s.nt.ApplyChannel(in.NotifyChannel)

	// 开关同样按「缺失就按凭据推导」处理：老客户端或脚本 PUT 时不会带这几个字段，
	// 一律当 false 会把用户正在用的渠道全关掉，而且下次打开页面才看得出来。
	// 算一次同时给链路和推送用：两边必须看到同一个值，否则会出现
	// 「长连接停了、页面却显示已启用」这种对不上的状态。
	feOn := enabledOrDefault(in.FeishuEnabled, feishuReady(in))
	tgOn := enabledOrDefault(in.TelegramEnabled, in.TelegramBotToken != "" && in.TelegramChatID != "")
	dtOn := enabledOrDefault(in.DingTalkEnabled, dingtalkReady(in))
	wcOn := enabledOrDefault(in.WeComEnabled, wecomReady(in))

	s.nt.ApplyFeishu(in.FeishuAppID, in.FeishuAppSecret, in.FeishuChatID, feOn)
	s.nt.ApplyTelegram(telegram.Config{
		Token:   in.TelegramBotToken,
		ChatID:  in.TelegramChatID,
		APIBase: in.TelegramAPIBase,
		Proxy:   in.TelegramProxy,
	}, tgOn)
	s.nt.ApplyDingTalk(dingtalk.Config{
		ClientID:       in.DingTalkClientID,
		ClientSecret:   in.DingTalkClientSecret,
		CardTemplateID: in.DingTalkCardTemplateID,
		ConversationID: in.DingTalkConversationID,
	}, dtOn)
	s.nt.ApplyWeCom(wecom.Config{
		BotID:  in.WeComBotID,
		Secret: in.WeComSecret,
		ChatID: in.WeComChatID,
	}, wcOn)
	s.nt.ApplyNotifyEnabled(feOn, tgOn, dtOn, wcOn)
}
