package model

import "time"

// DetectMode 检测模式。
type DetectMode string

const (
	// ModeAuto 按 tag 形态自动分配：数字版本号走 pin-watch，其余走 digest-only。
	ModeAuto DetectMode = "auto"
	// ModeDigestOnly 只比对当前 tag 的远端 digest 是否变化（适合 latest 这类浮动 tag）。
	ModeDigestOnly DetectMode = "digest-only"
	// ModePinWatch 锁定 tag 的同时巡检仓库 tag 列表，发现更高版本时提醒。
	ModePinWatch DetectMode = "pin-watch"
)

// UpdateMode 容器的更新模式，按精确容器名逐个控制。
//
// 默认 notify（等价于没有目标记录）：发现新版照旧推卡片等用户确认。
// auto 才是自动更新：巡检发现新版直接走更新链路，不问用户。
type UpdateMode string

const (
	UpdateModeNotify UpdateMode = "notify"
	UpdateModeAuto   UpdateMode = "auto"
)

// ContainerTarget 一个容器的更新模式设置。
type ContainerTarget struct {
	NodeID int64      `json:"node_id"` // 0 = 本机，>0 = 对应远程节点
	Name   string     `json:"name"`
	Mode   UpdateMode `json:"mode"`
}

// AutoNotifyPolicy 自动更新完成后的通知策略（全局）。
//
// 无论选哪种，结果都写进「历史」；策略只决定要不要主动推送消息。
// 失败始终单独推送，不受这个策略限制 —— 静默失败没人发现比刷屏更危险。
type AutoNotifyPolicy string

const (
	AutoNotifyAlways AutoNotifyPolicy = "always" // 每次都通知
	AutoNotifyNever  AutoNotifyPolicy = "never"  // 只写历史
	AutoNotifyDaily  AutoNotifyPolicy = "daily"  // 每天汇总一条
)

// AutoNotifyTimeDefault 每日汇总的默认推送时刻。老库没有这个字段，
// 保持升级前「每天 9 点后」的行为，用户不用重新设置。
const AutoNotifyTimeDefault = "09:00"

// NormalizeAutoNotifyTime 把设置值收敛成 24 小时制的 HH:MM。
//
// 空值来自老库；乱值来自手改库或旧客户端。两者都回落到默认值 ——
// 让调度器拿到一个解析不出的时间去比较，结果会是「永远不推」，
// 而且用户完全看不出原因。
func NormalizeAutoNotifyTime(v string) string {
	if len(v) != 5 || v[2] != ':' {
		return AutoNotifyTimeDefault
	}
	h0, h1, m0, m1 := v[0], v[1], v[3], v[4]
	if h0 < '0' || h0 > '2' || h1 < '0' || h1 > '9' ||
		m0 < '0' || m0 > '5' || m1 < '0' || m1 > '9' {
		return AutoNotifyTimeDefault
	}
	if (int(h0-'0')*10 + int(h1-'0')) > 23 {
		return AutoNotifyTimeDefault
	}
	return v
}

// AutoNotifyMinutes 返回当天推送时刻距零点的分钟数，供调度器比较。
func AutoNotifyMinutes(v string) int {
	t := NormalizeAutoNotifyTime(v)
	return (int(t[0]-'0')*10+int(t[1]-'0'))*60 + int(t[3]-'0')*10 + int(t[4]-'0')
}

// Status 镜像的当前判定状态。
type Status string

const (
	StatusUpToDate      Status = "up_to_date"
	StatusUpdatePending Status = "update_available" // 当前 tag 内容已变化
	StatusNewTag        Status = "new_version_tag"  // 仓库出现更高的版本 tag
	StatusUnknown       Status = "unknown"
	StatusIgnored       Status = "ignored"
)

// ImageOrigin 监控项的来源，决定它在页面上归到「容器」还是「镜像」。
//
// 这里刻意把「容器」和「镜像」分成两类记录，而不是混作一谈：
// 容器是「正在跑的东西」，更新它的代价是重建；镜像是「磁盘上的层」，
// 更新它只是重新拉取，删掉它也只是回收空间。两者的风险与操作完全不同，
// 混在一个列表里会让人分不清「我点更新到底动了什么」。
type ImageOrigin string

const (
	// OriginContainer 由本机容器发现：一条记录对应一个容器，
	// 更新动作 = 拉新镜像 + 按原配置重建该容器。
	OriginContainer ImageOrigin = "container"
	// OriginLocal 本机存在这个镜像，但没有任何容器在用它。
	// 页面上只给「删除」以回收磁盘 —— 有没有新版是容器维度的事，
	// 这里连状态都不展示，免得和容器的「可更新」混为一谈。
	OriginLocal ImageOrigin = "local"
	// OriginWatch 只来自 WATCH 配置的纯远端监控项，本机既无容器也无镜像。
	// 这种项只做「盯着仓库看有没有新版」，不涉及任何本地对象。
	OriginWatch ImageOrigin = "watch"
)

// Image 一个被监控的对象：可能是容器维度，也可能是镜像维度，见 ImageOrigin。
type Image struct {
	ID            int64       `json:"id"`
	Reference     string      `json:"reference"`      // 如 nginx:latest、ghcr.io/foo/bar:1.2.3
	ContainerID   string      `json:"container_id"`   // 关联的本地容器，非容器来源为空
	ContainerName string      `json:"container_name"` // 去掉前导 /
	Origin        ImageOrigin `json:"origin"`
	ImageID       string      `json:"image_id"`      // 本机镜像 ID（sha256:…），纯远端为空
	SizeBytes     int64       `json:"size_bytes"`    // 镜像占用字节，纯远端为 0
	ImageCreated  int64       `json:"image_created"` // 镜像构建时间（unix 秒）
	Dangling      bool        `json:"dangling"`      // 无 tag 的悬空镜像，无法比对版本
	LocalDigest   string      `json:"local_digest"`
	RemoteDigest  string      `json:"remote_digest"`
	LocalTag      string      `json:"local_tag"`
	LatestTag     string      `json:"latest_tag"` // 仓库中可用的更高版本 tag
	Aliases       []string    `json:"aliases"`    // 同 digest 的别名 tag
	Mode          DetectMode  `json:"mode"`
	ModeOverride  bool        `json:"mode_override"`
	Ignored       bool        `json:"ignored"`
	// IgnoredDigest 记录用户点「忽略本版本」时看到的那个远端摘要。
	//
	// 它与 Ignored 是两种粒度：Ignored 是「这个监控项我整个不要了」，
	// 一旦置位就不再查远端；IgnoredDigest 只针对**某一个版本**，
	// 远端摘要不变就不再打扰，仓库一旦推了新内容（摘要变了）照常通知。
	IgnoredDigest string `json:"ignored_digest"`
	// NotifiedTag / NotifiedDigest 记录「上一轮到底提醒过哪一版」。
	//
	// 去重不能再依赖通知记录本身：用户把已读历史清掉之后，那条记录就没了，
	// 扫描器会认为「从没提醒过」，于是同一版本每隔一轮就再推一次 —— 这正是
	// 「忽略或移除的提醒总是又出现」的根因。把「提醒过哪一版」记在监控项上，
	// 删历史只是删展示，不影响这个判断。
	//
	// 两个字段分别对应两种更新：NotifiedTag 用于「仓库出了更高版本 tag」，
	// NotifiedDigest 用于「同一个 tag 的内容变了」。仓库真推了新内容时，
	// 对应的值必然不同，照常提醒。
	NotifiedTag    string    `json:"notified_tag"`
	NotifiedDigest string    `json:"notified_digest"`
	Status         Status    `json:"status"`
	BaselineAt     time.Time `json:"baseline_at"` // 首次纳入监控的时间
	LastCheckedAt  time.Time `json:"last_checked_at"`
	LastError      string    `json:"last_error"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`

	// ComposeProject 这个容器所属的 compose 项目（来自容器标签），没有则为空。
	// 巡检时按它把「同一轮里同一项目的多个更新」合并成一条通知。
	ComposeProject string `json:"compose_project"`

	// ComposeService 这个容器在 compose 文件里的服务名。
	//
	// 容器名和服务名不一定相同（容器名还带项目前缀与序号），而 depends_on
	// 里写的是服务名 —— 想按依赖排序就必须有它，拿容器名去套会套不上。
	ComposeService string `json:"compose_service,omitempty"`

	// ComposeDeps 这个服务 depends_on 的服务名列表。
	//
	// 只在重建前用来排序：上游先换、下游后换，免得下游起来时上游正在重启。
	// 老 Agent 不上报这两个字段，取到空就按原顺序走，行为和以前完全一致。
	ComposeDeps []string `json:"compose_deps,omitempty"`
}

// LocalImage 是「镜像」标签页上的一行：本机真实存在的镜像，
// 叠加了库里对应的检测状态。它不落库，每次都是从 Docker 现读再拼装，
// 所以大小、创建时间这类信息永远是最新的。
type LocalImage struct {
	ID        string   `json:"id"`         // 镜像 ID，删除时用它最稳妥
	Name      string   `json:"name"`       // 镜像名（不含 tag）
	Tag       string   `json:"tag"`        // tag，无 tag 时为空
	Reference string   `json:"reference"`  // name:tag，无 tag 时为空
	SizeBytes int64    `json:"size_bytes"` // 占用字节（含共享层，仅作参考）
	Created   int64    `json:"created"`    // 构建时间（unix 秒）
	Dangling  bool     `json:"dangling"`   // 无 tag 的悬空镜像
	InUsed    bool     `json:"in_used"`    // 是否有容器在用它
	UsedBy    []string `json:"used_by"`    // 用到它的容器名
	// RemoteOnly 表示这只是「盯着远端仓库」的监控项，本机压根没有这份镜像：
	// 没有可删除的对象，也不该按「使用中 / 未使用」来归类。
	RemoteOnly bool   `json:"remote_only"`
	Status     Status `json:"status"`     // 检测状态，空串表示尚未纳入检测
	LatestTag  string `json:"latest_tag"` // 仓库中可用的更高版本 tag
	LastError  string `json:"last_error"`
	MonitorID  int64  `json:"monitor_id"` // 对应的库记录 ID，0 表示没有
	CheckMode  string `json:"check_mode"` // 检测模式的展示值
}

// NotificationKind 通知类型。
type NotificationKind string

const (
	// NotifNewVersion 当前 tag 指向的内容已变更（浮动 tag 场景）。
	NotifNewVersion NotificationKind = "new_version"
	// NotifNewTag 仓库出现了一个更高的独立版本 tag（锁定版本场景）。
	NotifNewTag NotificationKind = "new_tag"
)

// Channel 通知渠道。
//
// 同一时刻只有一个渠道是「生效渠道」：更新提醒只往那里发，按钮回调也只认它。
// 这样做的好处是每条通知归属明确 —— 后续要改状态时知道该去改哪条消息，
// 不必在多平台之间对账。想两个平台都收，等以后做「多渠道并存」再说。
type Channel string

const (
	ChannelFeishu   Channel = "feishu"
	ChannelTelegram Channel = "telegram"
	ChannelDingTalk Channel = "dingtalk"
	ChannelWeCom    Channel = "wecom"
)

// Valid 是否是已实现的渠道。
func (c Channel) Valid() bool {
	return c == ChannelFeishu || c == ChannelTelegram ||
		c == ChannelDingTalk || c == ChannelWeCom
}

// CardState 卡片/消息上承载的交互状态。
type CardState string

const (
	CardPending  CardState = "pending"  // 等待用户决定
	CardUpdating CardState = "updating" // 更新执行中
	CardDone     CardState = "done"     // 更新成功
	CardFailed   CardState = "failed"   // 更新失败
	CardRollback CardState = "rollback" // 更新失败已回滚
	CardIgnored  CardState = "ignored"  // 用户忽略
	CardSnoozed  CardState = "snoozed"  // 用户稍后
)

// Notification 一条更新提醒。
type Notification struct {
	ID            int64  `json:"id"`
	ImageRef      string `json:"image_ref"`
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name"`

	// NodeID 这条提醒来自哪台远程节点，0 表示本机。
	//
	// 本机的更新走 updater 直接重建；带 node_id 的要点「更新」就得先下发指令到
	// 那台机器，两条路完全不同，所以来源必须记在通知上 —— 按钮回调只带通知 ID，
	// 没有第二个地方能反查出来源。
	NodeID   int64  `json:"node_id"`
	NodeName string `json:"node_name"`

	// VersionKey 去重用的版本标识：有更高 tag 时是那个 tag，否则是远端摘要。
	//
	// 远端节点的快照每轮整体替换，没有地方像 images.notified_tag 那样
	// 长久记住「这一版说过了」，只能靠通知记录本身去重。
	VersionKey string `json:"-"`

	Kind          NotificationKind `json:"kind"`
	Title         string           `json:"title"`
	Body          string           `json:"body"`
	LocalSummary  string           `json:"local_summary"`  // 本地镜像摘要短码
	RemoteSummary string           `json:"remote_summary"` // 远端镜像摘要短码
	LocalTag      string           `json:"local_tag"`      // 当前锁定的 tag
	LatestTag     string           `json:"latest_tag"`
	Aliases       []string         `json:"aliases"`
	Read          bool             `json:"read"`
	CardState     CardState        `json:"card_state"`

	// CardDetail 卡片上那句结果说明，跟状态一起落库。
	//
	// 以前失败原因只活在 IM 卡片的那一版外观里：网页上只有一个「失败」徽章，
	// 到底是拉取镜像被墙、镜像名写错，还是容器起不来，用户完全看不出来，
	// 重启之后连卡片也变回一句「更新失败」。存下来，两边才有同一份依据。
	CardDetail string `json:"card_detail"`

	// ComposeProject 这条提醒合并的 compose 项目，空表示没合并（单容器提醒）。
	//
	// 同一项目里的服务通常一起发版：6 个服务是 6 条消息、点 6 次，手机上
	// 一次弹一屏。合并之后一条提醒覆盖整个项目，一个按钮依次更新全部。
	ComposeProject string `json:"compose_project"`
	// MemberCount 这条提醒覆盖几个容器。1（或 0，老数据）表示普通单容器提醒。
	MemberCount int `json:"member_count"`
	// Members 逐容器的更新项与结果，从 notification_members 载入。
	Members []NotificationMember `json:"members,omitempty"`

	// 这条通知推送到了哪个渠道、投递到哪个会话、对方的消息 ID。
	// 三者必须一起记：更新完成后要「原地改掉那条消息」，
	// 而不同渠道的定位方式不一样（飞书认 message_id，Telegram 要 chat_id + message_id）。
	//
	// 这两个字段是**主投递**（第一条发成功的），只为兼容老数据与前端展示而留。
	// 真正的全量投递记录在 Deliveries 里 —— 同时配了两个渠道时，一条提醒会各发一份。
	Channel   Channel `json:"channel"`
	ChatRef   string  `json:"chat_ref"`
	MessageID string  `json:"message_id"`

	Deliveries []Delivery `json:"deliveries,omitempty"`

	// TriggeredBy 记下这条通知是不是自动更新落下的静默记录（"auto"）。
	// 自动更新不推「是否更新」卡片，但要留一条记录用于版本去重与结果回写；
	// 节点回传 done/failed 时据此按自动更新策略推送，而不是当成用户手动点的那次。
	TriggeredBy string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// Delivery 一条通知在某一个渠道上的投递坐标。
//
// 为什么不能只留一个 channel/message_id：同时配了飞书和 Telegram 时，
// 同一条提醒会各发一份，两边的消息 ID 互不相干。
// 更新完成后要分别去改各自那条消息，否则另一个渠道会永远停在「待更新」。
type Delivery struct {
	Channel   Channel `json:"channel"`
	ChatRef   string  `json:"chat_ref"`
	MessageID string  `json:"message_id"`
}

// NotificationMember 一条合并提醒里的一个容器。
//
// 版本与结果都按容器分开记：同一个项目里 6 个服务可能各差一版，
// 更新也是一次只动一个 —— 谁成功了、谁失败了必须落到各自的格子里，
// 否则「6 个里成 3 个」这种情况只能给一句含糊的「部分成功」。
type NotificationMember struct {
	ContainerID   string `json:"container_id"`
	ContainerName string `json:"container_name"`
	ImageRef      string `json:"image_ref"`
	// VersionKey 这一版的服务端去重键（tag:xxx / digest:xxx），
	// 远端节点没有 images 表，只能靠它记住「这一版提醒过了」。
	VersionKey string `json:"-"`
	// Kind 这一项是「同 tag 内容变了」还是「出现了更高的版本 tag」。
	Kind          NotificationKind `json:"kind"`
	LocalTag      string           `json:"local_tag"`
	LatestTag     string           `json:"latest_tag"`
	LocalSummary  string           `json:"local_summary"`
	RemoteSummary string           `json:"remote_summary"`
	// State pending / updating / done / failed
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// AllMembers 这条提醒覆盖的容器列表。
//
// 老记录（合并功能之前建的）没有成员行，按主字段补一条出来 —— 调用方
// 不必到处判断「这条是老的还是新的」，更新流程对两者是同一条路径。
func (n *Notification) AllMembers() []NotificationMember {
	if len(n.Members) > 0 {
		return n.Members
	}
	if n.ContainerID == "" && n.ContainerName == "" && n.ImageRef == "" {
		return nil
	}
	return []NotificationMember{{
		ContainerID:   n.ContainerID,
		ContainerName: n.ContainerName,
		ImageRef:      n.ImageRef,
		VersionKey:    n.VersionKey,
		Kind:          n.Kind,
		LocalTag:      n.LocalTag,
		LatestTag:     n.LatestTag,
		LocalSummary:  n.LocalSummary,
		RemoteSummary: n.RemoteSummary,
		State:         string(n.CardState),
	}}
}

// IsGroup 这条提醒是不是合并了多个容器。
//
// 以成员行数兜底而不是只看 MemberCount：老库与新库混着用的时候，
// 那个计数列可能是 0，而成员行是实打实的。
func (n *Notification) IsGroup() bool {
	if len(n.Members) > 1 {
		return true
	}
	return n.MemberCount > 1
}

// TaskStatus 更新任务状态。
type TaskStatus string

const (
	TaskPending    TaskStatus = "pending"
	TaskRunning    TaskStatus = "running"
	TaskSuccess    TaskStatus = "success"
	TaskFailed     TaskStatus = "failed"
	TaskRolledBack TaskStatus = "rolled_back"
)

// Task 一次容器更新任务。
type Task struct {
	ID             int64  `json:"id"`
	NotificationID int64  `json:"notification_id"`
	ImageRef       string `json:"image_ref"`
	ContainerID    string `json:"container_id"`
	ContainerName  string `json:"container_name"`

	// NodeID 任务跑在哪台机器上，0 表示本机。
	//
	// 远端任务的 id 由 Hub 分配 —— Agent 自己也建了任务，但那份记录在它本地库里，
	// Hub 读不到。历史列表要让用户看清「这次重建发生在哪台机器」，
	// 就只能由 Hub 自己再记一份。
	NodeID   int64  `json:"node_id"`
	NodeName string `json:"node_name"`

	NewContainerID string     `json:"new_container_id"`
	Status         TaskStatus `json:"status"`
	TriggeredBy    string     `json:"triggered_by"` // feishu / web / auto
	Log            string     `json:"log"`
	Error          string     `json:"error"`
	BackupName     string     `json:"backup_name"` // 旧容器重命名后的名字，用于回滚
	StartedAt      *time.Time `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at"`
	CreatedAt      time.Time  `json:"created_at"`
}

// Scan 一次扫描记录。
type Scan struct {
	ID         int64     `json:"id"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Total      int       `json:"total"`
	WithUpdate int       `json:"with_update"`
	Notified   int       `json:"notified"`
	Forced     bool      `json:"forced"`
	Error      string    `json:"error"`
}

// NodeStatus 远程节点的在线状态。
type NodeStatus string

const (
	// NodeNever 已经生成过安装命令，但从来没连上来过。
	NodeNever NodeStatus = "never"
	// NodeOnline 心跳正常。
	NodeOnline NodeStatus = "online"
	// NodeOffline 连过，但心跳超时了。
	NodeOffline NodeStatus = "offline"
)

// Node 一台被监控的远程机器。
//
// 它不存任何「容器状态」——那是 NodeContainer 的事。这里只有身份与连通性：
// 是谁、装的时候填的哪个地址、Agent 什么版本、最后一次心跳在什么时候。
// 把这些和容器数据分开，是因为节点掉线时要显示的恰恰是「最后已知状态 + 已掉线」，
// 两类信息混在一张表里会让人分不清哪个是实时值。
type Node struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	HubURL string `json:"hub_url"` // 生成安装命令时用户填的 Hub 地址
	Note   string `json:"note"`
	// 以下由 Agent 注册时上报
	Hostname     string     `json:"hostname"`
	OS           string     `json:"os"`
	Arch         string     `json:"arch"`
	AgentVersion string     `json:"agent_version"`
	Protocol     int        `json:"protocol"`
	Status       NodeStatus `json:"status"`
	LastSeenAt   time.Time  `json:"last_seen_at"`
	// LastReportAt 最近一次收到容器快照的时间。零值表示「连上了但还没交过卷」——
	// 页面据此显示巡检中，而不是把「还没有数据」显示成「没有容器」。
	LastReportAt time.Time `json:"last_report_at"`
	// 统计值，查询时现算，不落库
	ContainerCount int       `json:"container_count"`
	UpdateCount    int       `json:"update_count"`
	CreatedAt      time.Time `json:"created_at"`
}

// NodeContainer 远程节点上报的一条容器观测值。
//
// 字段与 Image 高度重合是有意的：判定逻辑在 Agent 上跑，Hub 只是把它看到的东西
// 原样收下来展示。所以这里不带 size_bytes / image_created 这类「只有本机才用得上」
// 的信息，也不参与任何本地操作。
type NodeContainer struct {
	NodeID        int64       `json:"node_id"`
	ContainerID   string      `json:"container_id"`
	ContainerName string      `json:"container_name"`
	ImageRef      string      `json:"image_ref"`
	ImageID       string      `json:"image_id"`
	LocalTag      string      `json:"local_tag"`
	LocalDigest   string      `json:"local_digest"`
	RemoteDigest  string      `json:"remote_digest"`
	LatestTag     string      `json:"latest_tag"`
	Aliases       []string    `json:"aliases"`
	Origin        ImageOrigin `json:"origin"`
	Status        Status      `json:"status"`
	Mode          DetectMode  `json:"mode"`
	Ignored       bool        `json:"ignored"`
	LastError     string      `json:"last_error"`
	CheckedAt     time.Time   `json:"checked_at"`

	// ComposeProject 容器所属的 compose 项目，来自容器标签
	// com.docker.compose.project；docker run 建的容器为空。
	//
	// 一个项目里的服务通常一起发版，通知要按项目合并 —— 否则一次发 6 个服务
	// 就是 6 条消息、点 6 次。标签是唯一可靠依据，不能拿容器名前缀去猜。
	// 老 Agent 不上报这个字段，Hub 侧按空处理，退化成一条一条提醒。
	ComposeProject string `json:"compose_project,omitempty"`

	// ComposeService 该容器在 compose 文件里的服务名。
	//
	// 重建前按 depends_on 排顺序要用它：depends_on 里写的是服务名，
	// 而 container_name 还带着项目前缀和序号，两者不能互换着用。
	ComposeService string `json:"compose_service,omitempty"`

	// ComposeDeps 这个服务 depends_on 的服务名列表，同样是容器标签带回来的。
	//
	// 只是顺序依据：上游先重建、下游后重建。缺字段时（老 Agent）排不出依赖，
	// 那就保持快照原顺序 —— 不猜比乱猜安全。
	ComposeDeps []string `json:"compose_deps,omitempty"`
}

// NodeContainerView 列表页要的一行：快照 + 节点名。
//
// 单独一个结构而不是把 NodeName 塞进 NodeContainer，是因为 NodeContainer 是
// Agent 上报的原始形状，多一个字段就得在协议里也留着它 —— 而节点名是 Hub 侧
// 自己知道的，没必要让 Agent 重复上报。
type NodeContainerView struct {
	NodeContainer
	NodeName string `json:"node_name"`
}

// Settings 可在线调整的运行时设置。
type Settings struct {
	ScanInterval      int  `json:"scan_interval"`       // 秒，0 表示关闭周期扫描
	AutoUpdate        bool `json:"auto_update"`         // 无需确认直接更新
	RequireConfirm    bool `json:"require_confirm"`     //
	RollbackOnFailure bool `json:"rollback_on_failure"` //
	KeepOldContainer  bool `json:"keep_old_container"`  //

	// ExcludedContainers 是「移除监控」永久排除的容器名。
	//
	// 这里必须存容器名而不是监控记录 ID：删除记录后下一轮巡检会按当前容器
	// 重新建一条，ID 是新的；只有名字能跨巡检、重建和版本升级稳定认人。
	// 精确匹配，不做前缀 —— 排除 foo 不该顺手把 foobar 也藏了。
	ExcludedContainers []string `json:"excluded_containers"`

	// PruneOldImage 更新确认成功后删掉被替换下来的旧镜像。
	//
	// 用指针是为了区分「老库没有这个字段」与「用户显式关掉」：
	// 缺失时按开启处理（与上一版「删旧容器」的默认行为一致），
	// 若按 false 处理，用户升级上来会以为功能没做。
	PruneOldImage    *bool  `json:"prune_old_image"`
	HealthCheckWait  int    `json:"health_check_wait"` // 秒
	RegistryMirror   string `json:"registry_mirror"`
	RegistryInsecure bool   `json:"registry_insecure"`

	// NodeMirrorFollow 把上面这份加速地址下发给所有节点（默认开）。
	//
	// 节点的检测是 Agent 自己发 HTTP 请求，不经过 Docker 守护进程，
	// 所以宿主机配的 registry-mirrors 它一个都看不到 —— 这是那种
	// 「能拉镜像、节点页却整列未知」的一半原因。开着就由 Hub 统一决定。
	// 用指针是为了区分「老库没有这个字段」与「用户显式关掉」。
	NodeMirrorFollow *bool `json:"node_mirror_follow"`

	// NodeOfflineAlert 节点失联时推一条消息（默认开）。
	NodeOfflineAlert *bool `json:"node_offline_alert"`
	// NodeOfflineAfter 失联多久才算数（**分钟**），默认 10。
	//
	// 不能比「Agent 自动升级耗时」还短：升级会主动停容器再重建，
	// 那几十秒的断线是计划内的，报了就是误报。
	NodeOfflineAfter int `json:"node_offline_after"`

	// 设置页当前打开的那一栏（feishu / telegram / dingtalk），只影响显示哪份表单，
	// **不决定消息发给谁** —— 填好且开着开关的渠道都会收到。
	NotifyChannel string `json:"notify_channel"`

	// 每个渠道一个总开关：关掉后配置全部保留，只是不再往这里推新提醒。
	//
	// 用指针是为了区分「没设置过」与「显式关闭」：老库升级上来压根没有这几个字段，
	// 若把缺失一律当 false，用户在升级那一刻就会莫名收不到提醒。
	// 字段为 nil 时由 LoadSettings 按「凭据齐不齐」推导。
	FeishuEnabled   *bool `json:"feishu_enabled"`
	TelegramEnabled *bool `json:"telegram_enabled"`
	DingTalkEnabled *bool `json:"dingtalk_enabled"`
	WeComEnabled    *bool `json:"wecom_enabled"`

	// 飞书凭据放在设置里而不是只在环境变量里：应用装好后用户直接进页面填，
	// 不用回到安装向导；环境变量只作为首次启动的初值。
	FeishuAppID     string `json:"feishu_app_id"`
	FeishuAppSecret string `json:"feishu_app_secret"`
	FeishuChatID    string `json:"feishu_chat_id"`

	// Telegram：Bot Token 由 BotFather 生成，chat_id 决定消息落到哪个会话。
	// APIBase 可以换成自建反代 —— api.telegram.org 在部分网络下直连不通。
	// Proxy 是更省事的办法：家里 NAS 上通常已经跑着 Clash 之类，填它的 http 端口即可。
	TelegramBotToken string `json:"telegram_bot_token"`
	TelegramChatID   string `json:"telegram_chat_id"`
	TelegramAPIBase  string `json:"telegram_api_base"`
	TelegramProxy    string `json:"telegram_proxy"`

	// 钉钉：企业内部应用 + Stream 长连接（免公网）+ 互动卡片。
	// 卡片模板必须先在钉钉卡片平台搭好并发布，代码只填数据、不定义结构。
	// 会话 ID 由机器人在群里收到消息时自动汇报，不需要手工抄。
	DingTalkClientID       string `json:"dingtalk_client_id"`
	DingTalkClientSecret   string `json:"dingtalk_client_secret"`
	DingTalkCardTemplateID string `json:"dingtalk_card_template_id"`
	DingTalkConversationID string `json:"dingtalk_conversation_id"`

	// 企业微信：智能机器人 + 长连接（免公网）+ 模板卡片。
	// 与钉钉相反，卡片结构由代码定义，不用去后台搭模板；
	// 但卡片只能在按钮事件后 5 秒内更新，重建结果只能补发一条新消息。
	WeComBotID  string `json:"wecom_bot_id"`
	WeComSecret string `json:"wecom_secret"`
	WeComChatID string `json:"wecom_chat_id"`

	// 访问密码同样放在设置里：默认留空即不启用登录。
	// 本应用能重建任意容器（等同于系统最高权限），只在确实需要时开。
	AdminUser     string `json:"admin_user"`
	AdminPassword string `json:"admin_password"`

	// PushToken 给本机其它应用调用 POST /api/push 用的令牌。
	//
	// 留空表示这个接口不存在（返回 403），必须先在设置页生成一个 ——
	// 默认敞开的话，端口一暴露出去就是个任人使用的消息推送机。
	// 它独立于访问密码：调用方是别的程序，不该被逼着保管管理员口令。
	PushToken string `json:"push_token"`

	// AgentAutoUpgrade 节点上的 Agent 是否自动跟随 Hub 升级。
	//
	// 用指针是为了区分「没设置过」与「显式关闭」：老库升级上来没有这个字段，
	// 缺失时按开启处理 —— 用户装远程节点图的就是不用一台台登录，
	// 每次 Hub 升级都要重跑安装命令正好把这份便利抵消掉。
	AgentAutoUpgrade *bool `json:"agent_auto_upgrade"`

	// CheckUpdates 每天去 GitHub 看一眼自己有没有新版本，只提示、不自动安装。
	// 关掉就彻底不出网 —— 有些机器在内网，不想有任何多余的外连。
	CheckUpdates bool `json:"check_updates"`

	// SelfCheckProxy 自检访问 GitHub 时走的代理，形如 http://192.168.1.2:7890
	// 或 socks5h://192.168.1.2:1080。**通常不用填** —— 直连不通时程序会自动
	// 换公共加速；填了代理就不再走加速，因为代理更快更稳。
	SelfCheckProxy string `json:"selfcheck_proxy"`

	// SelfCheckMirror 手动指定 GitHub 加速前缀，形如 https://gh-proxy.com/。
	// 写法沿用 gh-proxy 系约定：把完整地址直接接在前缀后面。
	// 留空就用内置的公共加速清单；填了只走这一个，不再自动换。
	SelfCheckMirror string `json:"selfcheck_mirror"`

	// AutoNotifyPolicy 自动更新结果怎么通知：always / never / daily。
	// 老库没有这个字段，LoadSettings 里默认 always（和手动更新的行为一致）。
	AutoNotifyPolicy AutoNotifyPolicy `json:"auto_notify_policy"`

	// AutoNotifyTime 「每天汇总一条」的推送时刻，24 小时制 HH:MM。
	// 老库没有这个字段时回落到 09:00，和加这个选项之前的行为一致。
	AutoNotifyTime string `json:"auto_notify_time"`

	// ContainerTargets 每个容器的更新模式（notify / auto）。
	// 与设置一起读写：页面一次保存就把目标列表整体提交。
	ContainerTargets []ContainerTarget `json:"container_targets"`
}
