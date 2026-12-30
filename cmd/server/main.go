package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	// 飞牛等精简容器里没有 /usr/share/zoneinfo，光设 TZ=Asia/Shanghai 依旧按 UTC 走，
	// 每日汇总的「到点」会差 8 小时。把时区数据编进二进制，TZ 才真正生效。
	_ "time/tzdata"

	"github.com/haihaipypy/autodocker/internal/api"
	"github.com/haihaipypy/autodocker/internal/config"
	"github.com/haihaipypy/autodocker/internal/dockerx"
	"github.com/haihaipypy/autodocker/internal/hub"
	"github.com/haihaipypy/autodocker/internal/hubproto"
	"github.com/haihaipypy/autodocker/internal/hubserver"
	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/notify"
	"github.com/haihaipypy/autodocker/internal/notify/feishu"
	"github.com/haihaipypy/autodocker/internal/registry"
	"github.com/haihaipypy/autodocker/internal/scanner"
	"github.com/haihaipypy/autodocker/internal/selfcheck"
	"github.com/haihaipypy/autodocker/internal/selfupgrade"
	"github.com/haihaipypy/autodocker/internal/store"
	"github.com/haihaipypy/autodocker/internal/updater"
)

func main() {
	// 升级 helper 必须在加载配置之前分流：它跑在一个临时容器里，没有环境变量、
	// 没有数据卷以外的东西，唯一要做的就是把旧容器换成新版或者原样退回去。
	if len(os.Args) > 1 && os.Args[1] == selfupgrade.HelperCommand {
		if err := selfupgrade.RunHelper(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "升级失败:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "启动失败:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// Agent 模式下把日志同时接进环形缓冲，随每次上报送到 Hub。
	// 目标机通常没有 SSH，出问题时唯一的线索就是这几十行。
	//
	// 注意这里是「攒一个 writer 列表再展开」，而不是直接传 *hub.Ring 的 nil：
	// 一个 nil 的具体类型指针装进 io.Writer 接口后并不等于 nil，
	// MultiWriter 会把它当有效 writer 调下去，然后在 Write 里空指针崩溃。
	var logRing *hub.Ring
	var logWriters []io.Writer
	if cfg.Mode == config.ModeAgent {
		logRing = hub.NewRing(200)
		logWriters = append(logWriters, logRing)
	}
	logger := newLogger(cfg.LogLevel, logWriters...)

	if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建数据目录失败: %w", err)
		}
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	// 上次进程若非正常退出，可能留下永远停在 running 的任务
	if n, rerr := st.RecoverStaleTasks(); rerr == nil && n > 0 {
		logger.Warn("已清理上次异常中断的更新任务", "count", n)
	}

	// 老库里节点自动更新与手动下发都记成 hub，借静默通知与流水回填来源。
	if n, rerr := st.BackfillAutoTaskTriggers(); rerr == nil && n > 0 {
		logger.Info("已回填历史节点自动更新来源", "count", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dk, err := dockerx.New(cfg.DockerHost)
	if err != nil {
		return err
	}
	defer dk.Close()

	pingCtx, cancelPing := context.WithTimeout(ctx, 10*time.Second)
	if perr := dk.Ping(pingCtx); perr != nil {
		logger.Warn("Docker 守护进程暂时不可达，将在扫描时重试", "err", perr)
	} else {
		logger.Info("已连接 Docker 守护进程", "host", cfg.DockerHost)
	}
	cancelPing()

	alignRegistryMirror(ctx, cfg, dk, logger)

	reg := registry.New(registry.Options{
		Mirrors:  registry.ParseMirrors(cfg.RegistryMirror),
		Insecure: cfg.RegistryInsecure,
		Auth:     cfg.RegistryAuth,
	})

	// 被监控端到此为止：往下都是网页、通知、自检，Agent 一个都不要。
	if cfg.Mode == config.ModeAgent {
		return runAgent(ctx, cfg, logger, st, dk, reg, logRing)
	}

	fs := feishu.New(feishu.Config{
		AppID:     cfg.FeishuAppID,
		AppSecret: cfg.FeishuAppSecret,
		ChatID:    cfg.FeishuChatID,
	})

	up := updater.New(dk, st, updater.Options{
		PullTimeout:       cfg.PullTimeout,
		PullMirrorTimeout: cfg.PullMirrorTimeout,
		Mirrors:           registry.ParseMirrors(cfg.RegistryMirror),
		StopTimeoutSec:    30,
		HealthCheckWait:   cfg.HealthCheckWait,
		RollbackOnFailure: cfg.RollbackOnFailure,
		KeepOldContainer:  cfg.KeepOldContainer,
		PruneOldImage:     cfg.PruneOldImage,
		SelfContainer:     cfg.SelfContainer,
		SelfContainerID:   cfg.SelfContainerID,
	}, logger)

	nt := notify.New(ctx, fs, st, up, logger)

	// 自检器只查版本、只给步骤，不碰二进制本身（见 internal/selfcheck 的包说明）
	self := selfcheck.New(logger)

	sc := scanner.New(dk, reg, st, scanner.Options{
		ExtraWatch:      cfg.Watch,
		SelfContainer:   cfg.SelfContainer,
		SelfContainerID: cfg.SelfContainerID,
		Concurrency:     4,
	}, logger)
	sc.SetNotifier(nt)
	// 自动更新复用 notify 的排队/重建/回滚链路；没有它时自动目标退化为普通提醒。
	sc.SetAutoUpdater(nt)

	// 远程节点接入点。Hub 只收上报、下发指令，判定逻辑在 Agent 那边。
	//
	// 两个回调把三块能力串起来：
	//   - Notifier：远端发现更新时由 Hub 统一发提醒（渠道凭据只在 Hub 上）；
	//   - OnOp：Agent 报回的进度用来把卡片从「更新中」翻成结果。
	//
	// 自动升级要读设置页里的开关，而设置属于 api.Server —— 它是后面才建的。
	// 用一个原子指针把「后建的 srv」接进来，比在这里复制一份设置初值可靠：
	// 用户在页面上关掉开关后，下一次节点连上来立刻就能读到新值。
	var settingsOwner atomic.Pointer[api.Server]

	hubsrv := hubserver.New(hubserver.Config{
		Version:        selfcheck.Version,
		ScanInterval:   int(cfg.ScanInterval / time.Second),
		Notifier:       nt,
		OnOp:           nt.NodeOpEvent,
		AutoUpdateNode: nt.AutoUpdateRemote,
		AgentImage:     selfcheck.AgentImage(cfg.AgentImage),
		AutoUpgrade: func() bool {
			srv := settingsOwner.Load()
			return srv != nil && srv.AgentAutoUpgrade()
		},
		// 加速地址与失联告警都从设置页现读：改完立刻生效，不用重启。
		// 同样走 atomic 指针，因为 api.Server 是后面才建的。
		Mirrors: func() *[]string {
			srv := settingsOwner.Load()
			if srv == nil {
				return nil // 页面还没建好：别动节点现有的配置
			}
			return srv.NodeMirrors()
		},
		OfflineAlert: func() (bool, time.Duration) {
			srv := settingsOwner.Load()
			if srv == nil {
				return false, 0
			}
			return srv.NodeOfflineAlert()
		},
		// 更新完删不删旧镜像也跟着设置页走：远端重建在 Agent 上执行，
		// 不随指令带下去的话，用户在 Hub 关掉之后节点仍会照删。
		PruneImage: func() bool {
			srv := settingsOwner.Load()
			if srv == nil {
				return true // 页面还没建好，与设置默认值保持一致
			}
			return srv.PruneOldImage()
		},
		PushText: func(pctx context.Context, title, body string) {
			if _, err := nt.Push(pctx, notify.PushRequest{Title: title, Body: body}); err != nil {
				// 没配任何渠道时这里必然失败，属于正常情况；
				// 告警本身已经写进日志，页面上的节点状态也照样会变。
				logger.Debug("节点告警未能推送", "title", title, "err", err)
			}
		},
	}, st, logger)
	// 进程重启后上一轮的「在线」不再成立：节点会重连，但页面不该在那之前
	// 显示一片绿。只改状态，不动失联记号 —— 同一次失联不重复报警。
	if err := st.MarkAllNodesOffline(); err != nil {
		logger.Warn("重置节点在线状态失败", "err", err)
	}
	go hubsrv.WatchOffline(ctx)
	// 反过来把节点通道交给通知服务：卡片上点「更新」时才知道往哪台机器发指令。
	nt.SetRemoteNodes(hubsrv)

	srv := api.New(api.Deps{
		Cfg:      cfg,
		Store:    st,
		Scanner:  sc,
		Updater:  up,
		Notify:   nt,
		Registry: reg,
		Docker:   dk,
		Self:     self,
		Hub:      hubsrv,
		Logger:   logger,
	})
	settingsOwner.Store(srv)
	// 自动更新的通知策略现读设置：页面改完立刻生效，不必重启。
	nt.SetAutoNotifyPolicy(func() model.AutoNotifyPolicy {
		return settingsOwner.Load().LoadSettings().AutoNotifyPolicy
	})
	// 节点自动更新与本机巡检共用开机延时窗口，避免 Agent 一连上就抢跑。
	nt.SetStartupAt(func() time.Time { return startupAt })
	// 以持久化设置为准（环境变量只作首次启动的初值）。
	// 飞书凭据也走这里下发，所以长连接在应用了设置之后就已经就绪 ——
	// 用户装完在网页里补填凭据时，保存动作会再次调用同一入口把它拉起来，
	// 不需要重启进程，因此这里不再单独启动长连接。
	settings := srv.LoadSettings()
	srv.ApplySettings(settings)

	// 上次若被强制退出，手动更新可能停在「更新中」：任务表已被 RecoverStaleTasks
	// 标失败，但通知卡片还卡着且没有按钮。必须在渠道凭据下发后（ApplySettings）
	// 收尾，这样 editDelivery 才能把手机上的卡片也改成带「重试更新」的失败态。
	if n := nt.RecoverInterruptedUpdates(); n > 0 {
		logger.Warn("已收尾上次中断的更新卡片", "count", n)
	}

	if msg := configHints(settings); msg != "" {
		logger.Warn("配置提示：" + msg)
	}
	if !srv.AuthEnabled() {
		logger.Info("未启用访问密码，打开页面即可直接使用；请勿把端口暴露到公网")
	}

	go scheduler(ctx, sc, srv, nt, logger)

	// 自检每天一次，开关读的是设置页里那一份（改了立即生效，不必重启）
	go self.Loop(ctx, func() bool { return srv.LoadSettings().CheckUpdates })

	baseHandler := srv.Handler()
	httpSrv := &http.Server{
		Handler:           baseHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// 显式用 tcp4（AF_INET）只监听 IPv4：飞牛应用审核要求不得监听公网 IPv6，
	// 即使地址被误写成 ":port" 也不会落入 Go 的 IPv6 双栈监听。
	ln, err := net.Listen("tcp4", cfg.ListenAddr())
	if err != nil {
		return err
	}

	// 飞牛统一网关：额外监听 Unix Socket（仅 fpk 运行时由 run.sh 传入 GATEWAY_SOCKET）。
	// 桌面入口走 https://<NAS>/app/Autodocker，由网关鉴权后转发到本 Socket，
	// 避开 HTTPS 桌面里 iframe 加载 http://<NAS>:19999 被 Mixed Content 拦截成白屏。
	// 19999 端口仍保留：直连、节点 Agent 与外部推送接口都还要走它。
	var gwSrv *http.Server
	if cfg.GatewaySocket != "" {
		if err := os.Remove(cfg.GatewaySocket); err != nil && !os.IsNotExist(err) {
			_ = ln.Close()
			return fmt.Errorf("清理网关 Socket 失败: %w", err)
		}
		gwLn, gerr := net.Listen("unix", cfg.GatewaySocket)
		if gerr != nil {
			_ = ln.Close()
			return fmt.Errorf("监听网关 Socket %s 失败: %w", cfg.GatewaySocket, gerr)
		}
		// 网关进程与包用户不一定是同一个 uid，按飞牛官方示例放开 Socket 文件权限。
		if err := os.Chmod(cfg.GatewaySocket, 0o666); err != nil {
			logger.Warn("设置网关 Socket 权限失败", "path", cfg.GatewaySocket, "err", err)
		}
		gwSrv = &http.Server{
			Handler:           api.GatewayPrefixHandler(baseHandler, cfg.GatewayPrefix),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			if err := gwSrv.Serve(gwLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("统一网关监听退出", "err", err)
			}
		}()
		logger.Info("已接入飞牛统一网关", "socket", cfg.GatewaySocket, "prefix", cfg.GatewayPrefix)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Info("收到退出信号，正在关闭服务")
		cancel()
		shutdownCtx, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		_ = httpSrv.Shutdown(shutdownCtx)
		if gwSrv != nil {
			_ = gwSrv.Shutdown(shutdownCtx)
		}
	}()

	logger.Info("AutoDocker 已启动",
		"version", selfcheck.Version,
		"port", cfg.Port,
		"scan_interval", cfg.ScanInterval.String(),
		"feishu_ready", fs.Configured(),
		"auth_enabled", cfg.AdminPassword != "")

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if gwSrv != nil {
		_ = os.Remove(cfg.GatewaySocket)
	}

	nt.Close()
	return nil
}

// 开机后 Docker 服务、网络、镜像源往往还没就绪，立刻扫描再自动更新容易拉失败。
// 首扫与定时扫描共用这个起点：扫描间隔设得再短（最小 30 秒）也绕不过延时。
const startupScanDelay = 10 * time.Minute

// 本机巡检与节点自动更新共用这一个开机延时终点。
var startupAt = time.Now().Add(startupScanDelay)

// scheduler 周期性触发扫描。用固定的短 tick 轮询「是否到点」，
// 这样在页面修改扫描间隔后无需重启即可生效。
func scheduler(ctx context.Context, sc *scanner.Scanner, srv *api.Server, nt *notify.Service, logger *slog.Logger) {
	last := startupAt
	firstScan := true

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			settings := srv.LoadSettings()
			// 到点后每一轮 tick 都交给通知层判断要不要推。去重由账本状态机负责，
			// 不用内存里的「今天推过了」标记 —— 那种标记一重启就丢，到点那一刻
			// 恰好没有更新就永久锁死当天。回执 / 汇总 / 补推都在那里统一处理。
			// 这段与扫描无关，开机延时期间照常判断。
			now := time.Now()
			if settings.AutoNotifyPolicy == model.AutoNotifyDaily &&
				now.Hour()*60+now.Minute() >= model.AutoNotifyMinutes(settings.AutoNotifyTime) {
				nt.PushAutoDailySummary(ctx)
			}
			if now.Before(startupAt) {
				continue
			}
			// 首扫到点就跑一次，之后才按扫描间隔；last 从 startupAt 起算，
			// 保证「首扫」和「下一轮定时扫描」都不会落进开机延时窗口。
			if !firstScan {
				interval := settings.ScanInterval
				if interval <= 0 {
					continue
				}
				if time.Since(last) < time.Duration(interval)*time.Second {
					continue
				}
			}
			firstScan = false
			last = time.Now()
			if _, err := sc.Scan(ctx, false); err != nil && !errors.Is(err, scanner.ErrScanRunning) {
				logger.Warn("扫描失败", "err", err)
			}
		}
	}
}

// configHints 汇总常见配置缺失，仅作提示不阻断启动。
//
// 判断依据是「实际生效的设置」而不是环境变量：飞书凭据现在存在数据库里，
// 只看环境变量会在每次重启时误报一遍「未配置飞书」。
func configHints(s model.Settings) string {
	var problems []string
	if s.FeishuAppID == "" || s.FeishuAppSecret == "" {
		problems = append(problems, "未配置飞书应用，发现新版本只能通过网页操作更新")
	}
	if s.FeishuChatID == "" {
		problems = append(problems, "未配置飞书接收群，通知无法推送")
	}
	return strings.Join(problems, "；")
}

// alignRegistryMirror 让「查 digest 用的加速器」与守护进程保持一致。
//
// 飞牛上 Docker 拉得动镜像，多半正是靠 daemon.json 里的 registry-mirrors；
// 而本服务查 digest 是自己发 HTTP 请求，不会继承那份配置，
// 于是很容易出现「镜像能拉、检测全是未知」。这里主动对齐一次。
//
// 放在这一层兜底而不是写进 config 的默认值里，是为了保住「沿用守护进程」
// 那条路 —— 直接给环境变量塞默认值会让守护进程的配置永远轮不到，属倒退。
func alignRegistryMirror(ctx context.Context, cfg *config.Config, dk *dockerx.Client, logger *slog.Logger) {
	if strings.TrimSpace(cfg.RegistryMirror) == "" {
		mctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		mirrors, merr := dk.RegistryMirrors(mctx)
		cancel()
		if merr == nil && len(mirrors) > 0 {
			cfg.RegistryMirror = strings.Join(mirrors, ",")
			logger.Info("已沿用 Docker 守护进程的镜像加速器", "mirrors", mirrors)
		}
	}
	if strings.TrimSpace(cfg.RegistryMirror) == "" {
		cfg.RegistryMirror = registry.DefaultMirror
		logger.Info("未配置镜像加速器，使用内置默认", "mirrors", registry.DefaultMirror)
	}
}

// runAgent 是被监控端的全部逻辑：巡检 → 上报 → 等指令。
//
// 这里刻意不建 HTTP 服务、不建通知渠道、不跑自检 ——
// Agent 不开任何端口，通知统一由 Hub 发。目标机上它等于一个不存在的东西。
func runAgent(ctx context.Context, cfg *config.Config, logger *slog.Logger,
	st *store.Store, dk *dockerx.Client, reg *registry.Client, ring *hub.Ring) error {

	actx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	sc := scanner.New(dk, reg, st, scanner.Options{
		ExtraWatch:      cfg.Watch,
		SelfContainer:   cfg.SelfContainer,
		SelfContainerID: cfg.SelfContainerID,
		Concurrency:     4,
		// Agent 只上报容器：镜像维度在这台机器上没有任何展示入口，
		// 而它的检测是串行的，访问不了 Docker Hub 的机器上能耗掉几十分钟。
		SkipImages: true,
		// 自升级用的 helper 与「改名待删」的旧容器不是用户的容器，
		// 出现在 Hub 的节点列表里只会让人困惑（还带着「可选更新」）。
		ExcludeContainers: selfupgrade.AuxContainers(cfg.SelfContainer),
	}, logger)
	// 刻意不注入 notifier：Agent 只上报，通知统一由 Hub 发。
	// scanner.notify() 在 notifier 为 nil 时只落库不推送，正好是这个语义。
	//
	// 但 updater 要建：1.8.0 起 Hub 可以下发「重建这个容器」，
	// 判定（要不要更新、更新到哪个 tag）仍留在 Agent 这边，Hub 只说重建谁。
	up := updater.New(dk, st, updater.Options{
		PullTimeout:       cfg.PullTimeout,
		PullMirrorTimeout: cfg.PullMirrorTimeout,
		Mirrors:           registry.ParseMirrors(cfg.RegistryMirror),
		StopTimeoutSec:    30,
		HealthCheckWait:   cfg.HealthCheckWait,
		RollbackOnFailure: cfg.RollbackOnFailure,
		KeepOldContainer:  cfg.KeepOldContainer,
		PruneOldImage:     cfg.PruneOldImage,
		SelfContainer:     cfg.SelfContainer,
		SelfContainerID:   cfg.SelfContainerID,
	}, logger)

	// 上一轮自动升级如果发生过，结局记在数据卷里。这里读一次就删，
	// 随首份上报带给 Hub —— 用户能在节点页的日志里看到成败与原因。
	selfupgrade.Cleanup(actx, dk, logger)
	upgradeRes := selfupgrade.ConsumeResult()
	if upgradeRes != nil {
		if upgradeRes.OK {
			logger.Info("上次自动升级成功", "from", upgradeRes.From, "to", upgradeRes.Target)
		} else {
			logger.Warn("上次自动升级失败并已回滚", "from", upgradeRes.From,
				"to", upgradeRes.Target, "err", upgradeRes.Error)
		}
	}

	// 上一次 Hub 下发过的加速源先顶上：节点重启后、握手完成前也可能先扫一轮，
	// 那几秒不该退回内置默认（国内的机器退回默认基本等于整列「未知」）。
	// Hub 连上后会再下发一次，相同就不重复应用。
	initialMirrors := registry.ParseMirrors(cfg.RegistryMirror)
	if raw, ok, err := st.GetSetting(hub.MirrorsSettingKey); err == nil && ok && raw != "" {
		var saved []string
		if json.Unmarshal([]byte(raw), &saved) == nil && len(saved) > 0 {
			initialMirrors = saved
			logger.Info("沿用上次下发的镜像加速地址", "mirrors", strings.Join(saved, ","))
		}
	}

	hc := hub.New(hub.Config{
		HubURL:          cfg.HubURL,
		Token:           cfg.NodeToken,
		NodeName:        cfg.NodeName,
		Version:         selfcheck.Version,
		ScanInterval:    cfg.ScanInterval,
		SelfContainer:   cfg.SelfContainer,
		SelfContainerID: cfg.SelfContainerID,
		BaseMirrors:     registry.ParseMirrors(cfg.RegistryMirror),
		InitialMirrors:  initialMirrors,
		// Hub 说「用这些」就整体替换；说「清空」就回到 baseMirrors。
		// 两条路都要落到同一个客户端上，检测才真的会换源。
		OnMirrors: func(list []string) {
			reg.SetOptions(registry.Options{
				Mirrors:  list,
				Insecure: cfg.RegistryInsecure,
				Auth:     cfg.RegistryAuth,
			})
		},
	}, sc, st, dk, up, logger, ring)
	if upgradeRes != nil {
		hc.SetUpgradeResult(&hubproto.UpgradeResult{
			OK:     upgradeRes.OK,
			From:   upgradeRes.From,
			Target: upgradeRes.Target,
			Error:  upgradeRes.Error,
			At:     upgradeRes.FinishedAt,
		})
	}

	logger.Info("AutoDocker Agent 已启动",
		"version", selfcheck.Version,
		"hub", cfg.HubURL,
		"node", cfg.NodeName,
		"scan_interval", cfg.ScanInterval.String())

	return hc.Run(actx)
}

func newLogger(level string, extra ...io.Writer) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lv = slog.LevelDebug
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}

	var w io.Writer = os.Stdout
	if len(extra) > 0 {
		writers := []io.Writer{os.Stdout}
		for _, e := range extra {
			if e != nil {
				writers = append(writers, e)
			}
		}
		if len(writers) > 1 {
			w = io.MultiWriter(writers...)
		}
	}

	handler := slog.NewTextHandler(w, &slog.HandlerOptions{Level: lv})
	return slog.New(handler)
}
