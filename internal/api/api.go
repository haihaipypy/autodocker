// Package api 暴露 REST 接口并同源提供前端页面。
package api

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/haihaipypy/autodocker/internal/config"
	"github.com/haihaipypy/autodocker/internal/dockerx"
	"github.com/haihaipypy/autodocker/internal/hubserver"
	"github.com/haihaipypy/autodocker/internal/notify"
	"github.com/haihaipypy/autodocker/internal/registry"
	"github.com/haihaipypy/autodocker/internal/scanner"
	"github.com/haihaipypy/autodocker/internal/selfcheck"
	"github.com/haihaipypy/autodocker/internal/store"
	"github.com/haihaipypy/autodocker/internal/updater"
	"github.com/haihaipypy/autodocker/web"
)

// Deps 服务的全部依赖。
type Deps struct {
	Cfg      *config.Config
	Store    *store.Store
	Scanner  *scanner.Scanner
	Updater  *updater.Updater
	Notify   *notify.Service
	Registry *registry.Client
	Docker   *dockerx.Client
	Self     *selfcheck.Checker
	Hub      *hubserver.Server
	Logger   *slog.Logger
}

// Server HTTP 服务。
type Server struct {
	cfg  *config.Config
	st   *store.Store
	sc   *scanner.Scanner
	up   *updater.Updater
	nt   *notify.Service
	reg  *registry.Client
	dk   *dockerx.Client
	self *selfcheck.Checker
	hub  *hubserver.Server
	log  *slog.Logger

	// 访问密码可以在设置页随时改，所以不能直接读 cfg —— 那是启动时定死的。
	authMu   sync.RWMutex
	authUser string
	authPass string

	// 首页「未使用镜像」那格要问 Docker 才知道，而 stats 是 5 秒一轮的轮询，
	// 用一层短缓存兜住，别每轮都去翻一遍镜像与容器列表。
	// unusedOK = 上次是否真的读到过：读不到时前端显示「—」，不显示假的 0。
	unusedMu    sync.Mutex
	unusedCount int
	unusedOK    bool
	unusedAt    time.Time
}

// New 构造 HTTP 服务。
func New(d Deps) *Server {
	s := &Server{
		cfg:  d.Cfg,
		st:   d.Store,
		sc:   d.Scanner,
		up:   d.Updater,
		nt:   d.Notify,
		reg:  d.Registry,
		dk:   d.Docker,
		self: d.Self,
		hub:  d.Hub,
		log:  d.Logger,
	}
	// 环境变量里的凭据只作首次启动的初值，之后以数据库里的设置为准
	s.authUser, s.authPass = d.Cfg.AdminUser, d.Cfg.AdminPassword
	return s
}

// auth 读取当前生效的访问凭据。
func (s *Server) auth() (user, pass string) {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.authUser, s.authPass
}

// setAuth 更新访问凭据。pass 为空表示关闭登录。
func (s *Server) setAuth(user, pass string) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.authUser, s.authPass = strings.TrimSpace(user), pass
}

// AuthEnabled 是否启用了访问密码。
func (s *Server) AuthEnabled() bool {
	_, pass := s.auth()
	return pass != ""
}

// Handler 组装路由。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/stats", s.handleStats)

	// 「容器」与「镜像」是两个维度的东西，接口也分开：
	// 容器能重建、镜像只能重拉或删除，混在一个列表里用户分不清点下去动了什么。
	mux.HandleFunc("GET /api/containers", s.handleListContainers)
	mux.HandleFunc("GET /api/containers/update-modes", s.handleListUpdateModes)
	mux.HandleFunc("PUT /api/containers/{name}/update-mode", s.handleContainerUpdateMode)
	mux.HandleFunc("GET /api/images", s.handleListImages)
	mux.HandleFunc("POST /api/images", s.handleAddImage)
	mux.HandleFunc("POST /api/images/pull", s.handlePullImage)
	mux.HandleFunc("POST /api/images/remove", s.handleRemoveLocalImages)
	mux.HandleFunc("DELETE /api/images/{id}", s.handleDeleteImage)
	mux.HandleFunc("POST /api/images/restore", s.handleRestoreContainer)
	mux.HandleFunc("PUT /api/images/{id}/ignored", s.handleIgnoreImage)
	mux.HandleFunc("PUT /api/images/{id}/mode", s.handleModeImage)

	mux.HandleFunc("POST /api/scan", s.handleScan)
	mux.HandleFunc("GET /api/scans", s.handleScans)

	mux.HandleFunc("GET /api/notifications", s.handleListNotifications)
	mux.HandleFunc("POST /api/notifications/{id}/read", s.handleReadNotification)
	// 在网页上直接对一条提醒执行更新（待处理 / 卡在更新中的都能点）。
	mux.HandleFunc("POST /api/notifications/{id}/update", s.handleNotificationUpdate)
	mux.HandleFunc("DELETE /api/notifications/{id}", s.handleDeleteNotification)
	mux.HandleFunc("POST /api/notifications/read-all", s.handleReadAll)
	mux.HandleFunc("DELETE /api/notifications/read", s.handleClearRead)

	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("GET /api/tasks/{id}", s.handleTaskDetail)
	mux.HandleFunc("POST /api/update", s.handleManualUpdate)

	// 首启设置访问账号密码：没设密码时唯一允许写入设置的接口。
	mux.HandleFunc("POST /api/setup", s.handleSetup)

	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handlePutSettings)

	// 外部应用推送：本机其它程序带推送令牌调用，把消息推到已配好的通知渠道。
	// 令牌的生成与撤销走网页登录，调用这个接口本身不需要管理员口令。
	mux.HandleFunc("POST /api/push", s.handlePush)
	mux.HandleFunc("POST /api/push/token", s.handleRotatePushToken)
	mux.HandleFunc("DELETE /api/push/token", s.handleRevokePushToken)

	mux.HandleFunc("POST /api/feishu/test", s.handleFeishuTest)
	// 飞书链路状态：长连接是否就绪、服务启动以来收没收到过按钮回调
	mux.HandleFunc("GET /api/feishu/status", s.handleFeishuStatus)

	mux.HandleFunc("POST /api/telegram/test", s.handleTelegramTest)
	// 只验网络与 Token：不要求 chat_id，用来区分「连不上」和「没配会话」
	mux.HandleFunc("POST /api/telegram/check", s.handleTelegramCheck)
	// Telegram 链路状态：长轮询是否在跑、最近在哪些会话里收到过消息
	mux.HandleFunc("GET /api/telegram/status", s.handleTelegramStatus)

	mux.HandleFunc("POST /api/dingtalk/test", s.handleDingTalkTest)
	// 只验凭据：能不能换到 accessToken，不要求模板与会话
	mux.HandleFunc("POST /api/dingtalk/check", s.handleDingTalkCheck)
	// 钉钉链路状态：Stream 是否在跑、机器人在哪些群里收到过消息
	mux.HandleFunc("GET /api/dingtalk/status", s.handleDingTalkStatus)

	mux.HandleFunc("POST /api/wecom/test", s.handleWeComTest)
	// 企业微信链路状态：长连接是否在线、机器人在哪些会话里收到过消息
	mux.HandleFunc("GET /api/wecom/status", s.handleWeComStatus)

	// 注册表连通性诊断：列表里出现「未知」时用来定位到底是哪一环不通
	mux.HandleFunc("POST /api/registry/test", s.handleRegistryTest)

	// 自检更新：只报告「有没有新版本 + 怎么升」，不会自己动手升级
	mux.HandleFunc("GET /api/selfcheck", s.handleSelfCheck)
	mux.HandleFunc("POST /api/selfcheck", s.handleSelfCheckRun)

	// 远程节点：Agent 主动连进来，Hub 只收上报与下发指令。
	mux.HandleFunc("GET /api/agent/ws", s.hub.HandleWS)
	// 安装脚本本身不含任何机密（Hub 地址 + 镜像名），公开可读；
	// 生成「带令牌的完整命令」才需要登录。
	mux.HandleFunc("GET /api/agent/install.sh", s.handleInstallScript)
	mux.HandleFunc("GET /api/agent/binary", s.handleAgentBinary)
	mux.HandleFunc("GET /api/nodes", s.handleListNodes)
	mux.HandleFunc("POST /api/nodes", s.handleCreateNode)
	mux.HandleFunc("PUT /api/nodes/{id}", s.handleUpdateNode)
	mux.HandleFunc("DELETE /api/nodes/{id}", s.handleDeleteNode)
	mux.HandleFunc("POST /api/nodes/{id}/token", s.handleRotateNodeToken)
	mux.HandleFunc("POST /api/nodes/{id}/scan", s.handleNodeScan)
	mux.HandleFunc("POST /api/nodes/{id}/update", s.handleNodeUpdate)
	// 让节点把自己换成 Hub 这一版（1.8.4 起）。
	mux.HandleFunc("POST /api/nodes/{id}/upgrade", s.handleNodeUpgrade)
	mux.HandleFunc("GET /api/nodes/{id}/containers", s.handleNodeContainers)
	// 所有节点的容器快照，供列表页的「全部节点」视图用
	mux.HandleFunc("GET /api/node-containers", s.handleAllNodeContainers)

	mux.Handle("/", s.staticHandler())

	return s.withLogging(s.withAuth(mux))
}

// staticHandler 优先使用磁盘目录（便于开发时热改），否则回退到编译进二进制的内嵌资源。
//
// 一律禁掉强缓存。内嵌资源没有 mtime，浏览器只能按启发式规则猜缓存时长，
// 于是升级完 fpk 打开页面可能仍跑着上一版的 app.js —— 现象是「改了的界面没生效」，
// 很难往缓存上想。局域网里每次重传几十 KB 不值一提，别为这点流量留隐患。
func (s *Server) staticHandler() http.Handler {
	var h http.Handler
	if dir := s.cfg.StaticDir; dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			h = http.FileServer(http.Dir(dir))
		}
	}
	if h == nil {
		sub, err := fs.Sub(web.Files, ".")
		if err != nil {
			s.log.Error("加载内嵌前端资源失败", "err", err)
			return http.NotFoundHandler()
		}
		h = http.FileServer(http.FS(sub))
	}
	return noCache(h)
}

// noCache 给静态资源加上禁止缓存的响应头。
// 必须在 FileServer 之前设置：由 ServeContent 自己写头时不会覆盖已有值。
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		next.ServeHTTP(w, r)
	})
}

// publicAPIPath 自带鉴权、不依赖网页登录的接口。
// 必须精确匹配路径：用前缀判断会顺手把 /api/push/token 或 /api/agent/* 全放开。
func publicAPIPath(path string) bool {
	return path == "/api/push" || // 调用方带自己的令牌
		path == "/api/agent/ws" ||
		path == "/api/agent/install.sh" ||
		path == "/api/agent/binary"
}

// withAuth 在配置了访问密码时启用 HTTP Basic 认证。
// 本服务挂载了 docker.sock，权限等同于宿主机 root，所以**默认必须有密码**：
// 没设置时只允许读 /api/stats（前端据此进入初始化）与 /api/setup（设置凭据），
// 其余接口一律 401，避免审核或任何人打开页面就拿到一个裸奔的管理台。
//
// 只拦 /api 下的接口，静态页面本身必须能匿名打开：
// 页面被 401 挡住时浏览器会弹出原生登录框，而在飞牛桌面的 iframe 里，
// 这个弹框体验很差，部分壳还会直接判定页面不可用、显示成白屏。
// 所以改由页面自己渲染登录/初始化界面，拿到凭据后给每个请求带上 Authorization 头。
func (s *Server) withAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass := s.auth()
		if !strings.HasPrefix(r.URL.Path, "/api/") || publicAPIPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if pass == "" {
			// 首启：只放行初始化必需的两条，其余全部挡住。
			if r.URL.Path == "/api/stats" || r.URL.Path == "/api/setup" {
				next.ServeHTTP(w, r)
				return
			}
			writeErr(w, http.StatusUnauthorized, "请先设置访问账号和密码")
			return
		}
		if user == "" {
			user = "admin"
		}
		u, p, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(u), []byte(user)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p), []byte(pass)) != 1 {
			// 这里刻意不发 WWW-Authenticate：页面自己会弹登录层，而带上质询头后
			// 个别内嵌 WebView 壳会弹原生登录框甚至判定页面不可用变白屏。
			writeErr(w, http.StatusUnauthorized, "需要登录")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Hijack 把连接交还给调用方。WebSocket 升级必须走这一步：
// gorilla 拿到的是这层包装，如果不转发 Hijack，升级会直接失败并返回 500，
// 而日志里只会看到「response does not implement http.Hijacker」，很容易误判成客户端的问题。
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层 ResponseWriter 不支持 Hijack")
	}
	if r.status == http.StatusOK {
		// 升级成功后不会再写响应头，这里把状态记成 101，
		// 否则访问日志里所有 WS 连接都会显示 200。
		r.status = http.StatusSwitchingProtocols
	}
	return h.Hijack()
}

func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 前端资源不记日志，避免噪音
		if len(r.URL.Path) >= 4 && r.URL.Path[:4] == "/api" {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)
			s.log.Debug("http",
				"method", r.Method, "path", r.URL.Path,
				"status", rec.status, "cost", time.Since(start).String())
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- 响应辅助 ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if v == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(v)
}

func writeOK(w http.ResponseWriter, v any) { writeJSON(w, http.StatusOK, v) }

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decodeBody(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func pathID(r *http.Request, name string) (int64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("非法的 ID: " + raw)
	}
	return id, nil
}
