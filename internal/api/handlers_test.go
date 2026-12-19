package api

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/haihaipypy/autodocker/internal/config"
	"github.com/haihaipypy/autodocker/internal/dockerx"
	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/scanner"
	"github.com/haihaipypy/autodocker/internal/store"
)

// 「未使用镜像」这格的口径：按镜像 ID 去重、只要还有容器引用就不算。
// 数错了用户会照着去清理，结果是删了在用的镜像 —— 所以钉死在这里。
func TestCountUnusedImages(t *testing.T) {
	images := []dockerx.Image{
		{ID: "sha256:aaa", Tags: []string{"nginx:latest"}},         // 容器在用
		{ID: "sha256:bbb", Tags: []string{"redis:7", "redis:7.2"}}, // 没人用，两个 tag 算一个
		{ID: "sha256:ccc"}, // 悬空层，没人用，要算
		{ID: ""},           // 拿不到 ID 的读不懂，跳过
	}
	used := map[string]bool{"sha256:aaa": true}

	if got := countUnusedImages(images, used); got != 2 {
		t.Errorf("未使用镜像应为 2（redis + 悬空层），实际 %d", got)
	}

	// 同一 ID 重复出现（响应里有重复项时）不能数两遍
	dup := []dockerx.Image{{ID: "sha256:ddd"}, {ID: "sha256:ddd"}}
	if got := countUnusedImages(dup, nil); got != 1 {
		t.Errorf("同一镜像出现两次应只算一个，实际 %d", got)
	}

	// 全部在用 → 0
	if got := countUnusedImages(images[:1], used); got != 0 {
		t.Errorf("容器在用的镜像不该计入，实际 %d", got)
	}

	// 没有镜像 → 0
	if got := countUnusedImages(nil, used); got != 0 {
		t.Errorf("空列表应为 0，实际 %d", got)
	}
}

// 「移除监控」要把镜像页里同一份镜像一起藏掉。
//
// 最容易写错的两版：一是按 tag 字符串比容器名（共用镜像会被误藏），
// 二是把排除名单当前缀匹配（排除 foo 会顺手藏掉 foobar）。
func TestExcludedContainerHidesOnlyItsOwnImages(t *testing.T) {
	containers := []dockerx.Container{
		{Name: "fnmusic-sources", ImageID: "sha256:aaa", Image: "fnmusic:latest"},
		{Name: "shared-a", ImageID: "sha256:bbb", Image: "common:1.0"},
		{Name: "shared-b", ImageID: "sha256:bbb", Image: "common:1.0"},
		{Name: "foobar", ImageID: "sha256:ccc", Image: "foo:latest"},
	}
	exIDs, exRefs, acIDs, acRefs := splitContainerImageUsage(containers, []string{" fnmusic-sources ", "foo"})

	cases := []struct {
		name string
		id   string
		ref  string
		want bool
	}{
		{"只被排除容器占用", "sha256:aaa", "fnmusic:latest", true},
		{"共用镜像照常显示", "sha256:bbb", "common:1.0", false},
		{"排除名不当前缀用", "sha256:ccc", "foo:latest", false},
		{"没有任何容器占用", "sha256:ddd", "idle:latest", false},
		{"只有 ID 也能认出", "sha256:aaa", "", true},
	}
	for _, c := range cases {
		if got := onlyExcludedImage(c.id, c.ref, exIDs, exRefs, acIDs, acRefs); got != c.want {
			t.Errorf("%s: onlyExcludedImage(%q, %q) = %v，期望 %v", c.name, c.id, c.ref, got, c.want)
		}
	}

	// 用户手动配的远端盯梢：即使本机那份镜像只被排除容器用着，也得留着。
	acRefs["fnmusic:latest"] = true
	if onlyExcludedImage("sha256:aaa", "fnmusic:latest", exIDs, exRefs, acIDs, acRefs) {
		t.Error("手动盯梢的镜像不能被排除名单连带藏掉")
	}
}

// 推送接口的鉴定：令牌没生成时一律不放行。
//
// 这里最容易写错的一版是「两边都为空就算匹配」—— 那等于令牌没生成时
// 接口对所有人敞开，而用户以为自己什么都没开。
func TestMatchPushToken(t *testing.T) {
	const want = "0123456789abcdef0123456789abcdef"

	req := func(pairs ...string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/push", nil)
		for i := 0; i+1 < len(pairs); i += 2 {
			r.Header.Set(pairs[i], pairs[i+1])
		}
		return r
	}

	cases := []struct {
		name string
		req  *http.Request
		want string
		ok   bool
	}{
		{"正确令牌", req("X-Push-Token", want), want, true},
		{"令牌首尾空格", req("X-Push-Token", "  "+want+"  "), want, true},
		{"Bearer 写法", req("Authorization", "Bearer "+want), want, true},
		{"bearer 小写", req("Authorization", "bearer "+want), want, true},
		{"令牌错误", req("X-Push-Token", "ffffffffffffffffffffffffffffffff"), want, false},
		{"没带令牌", req(), want, false},
		{"只带 Basic", req("Authorization", "Basic YWRtaW46eA=="), want, false},
		{"接口未启用时带什么都拒绝", req("X-Push-Token", ""), "", false},
		{"接口未启用时带空串也拒绝", req(), "", false},
	}
	for _, c := range cases {
		if got := matchPushToken(c.req, c.want); got != c.ok {
			t.Errorf("%s: matchPushToken = %v，期望 %v", c.name, got, c.ok)
		}
	}
}

// 令牌必须够长、够随机、每次都不一样。
func TestNewPushToken(t *testing.T) {
	a, err := newPushToken()
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}
	if len(a) != pushTokenBytes*2 {
		t.Fatalf("长度应为 %d 个 hex 字符，得到 %d", pushTokenBytes*2, len(a))
	}
	if _, err := hex.DecodeString(a); err != nil {
		t.Fatalf("不是合法 hex: %v", err)
	}
	b, _ := newPushToken()
	if a == b {
		t.Fatal("两次生成不该相同")
	}
}

// 推送接口不走网页登录，但**只放行它自己**。
//
// 令牌的生成与撤销必须留在登录后面：放行范围一旦写成前缀匹配（/api/push），
// 任何人不登录就能把令牌换掉 —— 这比令牌泄露还糟，等于直接接管了推送口。
func TestPushPathSkipsBasicAuthOnlyItself(t *testing.T) {
	s := &Server{}
	s.setAuth("admin", "secret")

	reached := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot) // 走到这里说明被放行了
	})
	h := s.withAuth(reached)

	cases := []struct {
		path string
		auth bool
		want int
	}{
		{"/api/push", false, http.StatusTeapot},
		{"/api/push", true, http.StatusTeapot},
		{"/api/push/token", false, http.StatusUnauthorized},
		{"/api/push/token", true, http.StatusTeapot},
		{"/api/settings", false, http.StatusUnauthorized},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodPost, c.path, nil)
		if c.auth {
			req.SetBasicAuth("admin", "secret")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s auth=%v: 状态码 %d，期望 %d", c.path, c.auth, rec.Code, c.want)
		}
	}
}

// 默认必须有访问密码：没设置前只放行初始化与自带令牌的回调，
// 其余 /api 一律 401 —— 否则审核或任何人打开页面就拿到一个裸奔的管理台。
func TestWithAuthLocksDownBeforeSetup(t *testing.T) {
	s := &Server{}
	h := s.withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot) // 走到这里说明被放行了
	}))

	cases := []struct {
		path string
		want int
	}{
		{"/api/stats", http.StatusTeapot}, // 前端据此进入初始化界面
		{"/api/setup", http.StatusTeapot},
		{"/api/push", http.StatusTeapot}, // 自带令牌
		{"/api/agent/install.sh", http.StatusTeapot},
		{"/api/containers", http.StatusUnauthorized},
		{"/api/settings", http.StatusUnauthorized},
		{"/api/push/token", http.StatusUnauthorized}, // 精确匹配，不能放前缀
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.want {
			t.Errorf("未设密码时 %s: 状态码 %d，期望 %d", c.path, rec.Code, c.want)
		}
	}

	// 设置密码后，同样的接口必须带正确凭据才能过。
	s.setAuth("admin", "secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("设置密码后 stats 应要求登录，实际 %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	req.SetBasicAuth("admin", "secret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot {
		t.Errorf("凭据正确应放行，实际 %d", rec.Code)
	}
}

// 首启设置：写入数据库并即时生效；第二次调用必须拒绝，
// 否则接口本身就成了绕过登录改密码的入口。
func TestSetupWritesCredentialsOnce(t *testing.T) {
	s, _ := newSettingsServer(t)
	if s.AuthEnabled() {
		t.Fatal("初始不该有密码")
	}
	req := httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"user":"boss","password":"secret123"}`))
	rec := httptest.NewRecorder()
	s.handleSetup(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("设置失败 %d: %s", rec.Code, rec.Body.String())
	}
	if !s.AuthEnabled() {
		t.Fatal("设置后应立即启用登录")
	}
	got := s.LoadSettings()
	if got.AdminUser != "boss" || got.AdminPassword != "secret123" {
		t.Fatalf("凭据应落库，实际 %q / %q", got.AdminUser, got.AdminPassword)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"password":"another123"}`))
	rec = httptest.NewRecorder()
	s.handleSetup(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("已设置时应返回 409，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if s.LoadSettings().AdminPassword != "secret123" {
		t.Fatal("第二次调用不能改掉已有密码")
	}

	// 太短的密码拒绝，避免审核员或用户设出一键就能猜到的口令。
	short, _ := newSettingsServer(t)
	req = httptest.NewRequest(http.MethodPost, "/api/setup", strings.NewReader(`{"password":"123"}`))
	rec = httptest.NewRecorder()
	short.handleSetup(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("短密码应返回 400，实际 %d", rec.Code)
	}
}

// 1.12.0 两个新设置的默认值，以及「下发给节点」的三态。
//
// 老库升上来没有这两个字段。当成关闭的话，用户会莫名其妙既收不到失联告警、
// 节点也不会跟着 Hub 换源 —— 两件都是「静默不工作」的类型，最难发现。
func newSettingsServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatalf("打开库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Server{st: st, cfg: &config.Config{}}, st
}

func TestNodeSettingsDefaults(t *testing.T) {
	s, _ := newSettingsServer(t)

	on, after := s.NodeOfflineAlert()
	if !on {
		t.Error("失联告警默认应当开着")
	}
	if after != 10*time.Minute {
		t.Errorf("默认阈值应为 10 分钟，实际 %v", after)
	}

	m := s.NodeMirrors()
	if m == nil {
		t.Fatal("默认应当下发（哪怕是空列表），实际是 nil 表示不下发")
	}
	if len(*m) != 0 {
		t.Errorf("没填地址时应当下发空列表（让节点回到自己的配置），实际 %v", *m)
	}
}

// 关掉开关就一个字节都不发：节点保留自己当前在用的源。
func TestNodeMirrorsOffSendsNothing(t *testing.T) {
	s, _ := newSettingsServer(t)
	off := false
	if err := s.saveSettings(model.Settings{RegistryMirror: "docker.1ms.run", NodeMirrorFollow: &off}); err != nil {
		t.Fatal(err)
	}
	if m := s.NodeMirrors(); m != nil {
		t.Fatalf("开关关着不该下发，实际 %v", *m)
	}
}

// 开了就整体替换：顺序就是回退优先级，合并不接受。
func TestNodeMirrorsSendsConfiguredList(t *testing.T) {
	s, _ := newSettingsServer(t)
	on := true
	if err := s.saveSettings(model.Settings{
		RegistryMirror: "docker.1ms.run, docker.xuanyuan.me", NodeMirrorFollow: &on,
	}); err != nil {
		t.Fatal(err)
	}
	m := s.NodeMirrors()
	if m == nil || len(*m) != 2 {
		t.Fatalf("应当下发两个地址，实际 %v", m)
	}
	if (*m)[0] != "docker.1ms.run" || (*m)[1] != "docker.xuanyuan.me" {
		t.Errorf("顺序要保持配置里的先后，实际 %v", *m)
	}
}

// 阈值低于下限就抬到 2 分钟：填 5 秒等于每轮心跳抖一下都告警。
func TestNodeOfflineAfterClamped(t *testing.T) {
	s, _ := newSettingsServer(t)
	on := true
	if err := s.saveSettings(model.Settings{NodeOfflineAlert: &on, NodeOfflineAfter: 1}); err != nil {
		t.Fatal(err)
	}
	_, after := s.NodeOfflineAlert()
	if after != 2*time.Minute {
		t.Errorf("低于下限应抬到 2 分钟，实际 %v", after)
	}

	if err := s.saveSettings(model.Settings{NodeOfflineAlert: &on, NodeOfflineAfter: 30}); err != nil {
		t.Fatal(err)
	}
	if _, after := s.NodeOfflineAlert(); after != 30*time.Minute {
		t.Errorf("填 30 分钟应当照用，实际 %v", after)
	}
}

// 「移除监控」按容器名永久排除：同一名字重复移除不能堆出一串重复项，
// 恢复时只摘掉指定的那一个，别的容器不受影响。
func TestExcludedContainersHelpers(t *testing.T) {
	got, changed := addExcludedContainer(nil, "  fmussic-sources  ")
	if !changed || len(got) != 1 || got[0] != "fmussic-sources" {
		t.Fatalf("首次排除应当规整空格后加入，实际 %v / %v", got, changed)
	}
	got, changed = addExcludedContainer(got, "fmussic-sources")
	if changed || len(got) != 1 {
		t.Fatalf("重复排除不该动名单，实际 %v / %v", got, changed)
	}
	got, changed = addExcludedContainer(got, "lucky")
	if !changed || len(got) != 2 {
		t.Fatalf("第二个容器应当加上，实际 %v / %v", got, changed)
	}
	got, changed = removeExcludedContainer(got, "  fmussic-sources ")
	if !changed || len(got) != 1 || got[0] != "lucky" {
		t.Fatalf("恢复只应摘掉指定容器，实际 %v / %v", got, changed)
	}
	got, changed = removeExcludedContainer(got, "fmussic-sources")
	if changed || len(got) != 1 {
		t.Fatalf("恢复不存在的容器不该动名单，实际 %v / %v", got, changed)
	}
}

// 保存别的设置时不能把永久排除名单抹掉。
func TestExcludedContainersSurviveSettingsSave(t *testing.T) {
	s, _ := newSettingsServer(t)
	set := s.LoadSettings()
	set.ExcludedContainers = []string{"fmussic-sources"}
	if err := s.saveSettings(set); err != nil {
		t.Fatal(err)
	}

	var in model.Settings
	in.ScanInterval = 60
	before := s.LoadSettings()
	if in.ExcludedContainers == nil {
		in.ExcludedContainers = before.ExcludedContainers
	}
	if err := s.saveSettings(in); err != nil {
		t.Fatal(err)
	}
	got := s.LoadSettings().ExcludedContainers
	if len(got) != 1 || got[0] != "fmussic-sources" {
		t.Fatalf("排除名单不该被一次无关的设置保存清掉，实际 %v", got)
	}
}

// 删除监控记录必须把容器名写进排除名单，恢复接口则把它摘掉。
// 只测辅助函数不够 —— 真正容易写错的是 handler 里「先存名单再删记录」的顺序。
func TestRemoveMonitorPersistsExclusion(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Server{
		st:  st,
		cfg: &config.Config{},
		sc:  scanner.New(nil, nil, st, scanner.Options{}, slog.New(slog.NewTextHandler(io.Discard, nil))),
	}
	id, err := st.UpsertImage(&model.Image{
		Reference:     "fmussic-sources:latest",
		ContainerID:   "c1",
		ContainerName: "fmussic-sources",
		Origin:        model.OriginContainer,
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/images/"+strconv.FormatInt(id, 10), nil)
	req.SetPathValue("id", strconv.FormatInt(id, 10))
	rec := httptest.NewRecorder()
	s.handleDeleteImage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("删除失败 %d: %s", rec.Code, rec.Body.String())
	}
	got := s.LoadSettings().ExcludedContainers
	if len(got) != 1 || got[0] != "fmussic-sources" {
		t.Fatalf("删除后应写入排除名单，实际 %v", got)
	}
	if _, err := st.GetImage(id); err == nil {
		t.Fatal("监控记录应已删除")
	}

	req = httptest.NewRequest(http.MethodPost, "/api/images/restore", strings.NewReader(`{"name":"fmussic-sources"}`))
	rec = httptest.NewRecorder()
	s.handleRestoreContainer(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复失败 %d: %s", rec.Code, rec.Body.String())
	}
	if got := s.LoadSettings().ExcludedContainers; len(got) != 0 {
		t.Fatalf("恢复后排除名单应为空，实际 %v", got)
	}
}

// 自动更新通知策略：老库没有这个字段，必须默认「每次通知」。
// 若默认成不通知，用户升级后会不知道容器已经被自动重建过。
func TestAutoNotifyPolicyDefaultsToAlways(t *testing.T) {
	s, _ := newSettingsServer(t)
	if got := s.LoadSettings().AutoNotifyPolicy; got != model.AutoNotifyAlways {
		t.Fatalf("老库默认应为 always，实际 %q", got)
	}
}

// 非法策略（手改库 / 旧版本残留）一律回落到 always，不能静默吞掉所有结果。
func TestAutoNotifyPolicyInvalidFallsBack(t *testing.T) {
	s, _ := newSettingsServer(t)
	set := s.LoadSettings()
	set.AutoNotifyPolicy = "sometimes"
	if err := s.saveSettings(set); err != nil {
		t.Fatal(err)
	}
	if got := s.LoadSettings().AutoNotifyPolicy; got != model.AutoNotifyAlways {
		t.Fatalf("非法值应回落 always，实际 %q", got)
	}
}

// 保存别的一些设置不能把容器更新模式清空：
// 前端每行独立提交模式，整份设置保存时不带这个字段。
func TestSaveSettingsKeepsContainerTargets(t *testing.T) {
	s, _ := newSettingsServer(t)
	if err := s.st.SetContainerTarget("web", "auto"); err != nil {
		t.Fatal(err)
	}
	var in model.Settings
	in.ScanInterval = 60
	if err := s.saveSettings(in); err != nil {
		t.Fatal(err)
	}
	got := s.LoadSettings().ContainerTargets
	if len(got) != 1 || got[0].Name != "web" || got[0].Mode != model.UpdateModeAuto {
		t.Fatalf("容器目标不该被一次无关的设置保存抹掉，实际 %+v", got)
	}
}

// 容器页每 5 秒重拉一次模式列表。这个接口以前直接吐 store 结构，没有 json tag
// → 序列化成大写 Name/Mode → 前端按小写读拿到 undefined → 用户刚选的「自动更新」
// 几秒后被轮询冲回「手动确认」。字段名钉死在这里。
func TestListUpdateModesUsesLowerCaseJSON(t *testing.T) {
	s, _ := newSettingsServer(t)
	if err := s.st.SetContainerTarget("web", "auto"); err != nil {
		t.Fatal(err)
	}
	if err := s.st.SetContainerTarget("db", "notify"); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.handleListUpdateModes(rec, httptest.NewRequest(http.MethodGet, "/api/containers/update-modes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d: %s", rec.Code, rec.Body.String())
	}
	raw := rec.Body.String()
	for _, bad := range []string{`"Name"`, `"Mode"`, `"UpdatedAt"`} {
		if strings.Contains(raw, bad) {
			t.Fatalf("不能把 store 结构直接吐出去（%s）: %s", bad, raw)
		}
	}

	var body struct {
		Targets []model.ContainerTarget `json:"targets"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v; %s", err, raw)
	}
	want := map[string]model.UpdateMode{
		"web": model.UpdateModeAuto,
		"db":  model.UpdateModeNotify,
	}
	if len(body.Targets) != len(want) {
		t.Fatalf("应有 %d 条，实际 %d: %s", len(want), len(body.Targets), raw)
	}
	for _, got := range body.Targets {
		if want[got.Name] != got.Mode {
			t.Errorf("%s: 模式 %q，期望 %q", got.Name, got.Mode, want[got.Name])
		}
	}
}

// 汇总时刻是后加的设置：老库必须保持升级前的 9 点，非法值也要回落，
// 否则用户填错一次就再也不会收到汇总，而且页面上完全看不出问题。
func TestAutoNotifyTimeDefaultAndRoundTrip(t *testing.T) {
	s, _ := newSettingsServer(t)
	if got := s.LoadSettings().AutoNotifyTime; got != model.AutoNotifyTimeDefault {
		t.Fatalf("老库默认应为 %s，实际 %q", model.AutoNotifyTimeDefault, got)
	}

	set := s.LoadSettings()
	set.AutoNotifyTime = "21:30"
	if err := s.saveSettings(set); err != nil {
		t.Fatal(err)
	}
	if got := s.LoadSettings().AutoNotifyTime; got != "21:30" {
		t.Fatalf("保存后应读回 21:30，实际 %q", got)
	}

	set = s.LoadSettings()
	set.AutoNotifyTime = "25:99"
	if err := s.saveSettings(set); err != nil {
		t.Fatal(err)
	}
	if got := s.LoadSettings().AutoNotifyTime; got != model.AutoNotifyTimeDefault {
		t.Fatalf("非法值应回落 %s，实际 %q", model.AutoNotifyTimeDefault, got)
	}
}

// 空表时返回 [] 而不是 null，和 /api/settings 口径一致。
func TestListUpdateModesEmptyIsArray(t *testing.T) {
	s, _ := newSettingsServer(t)
	rec := httptest.NewRecorder()
	s.handleListUpdateModes(rec, httptest.NewRequest(http.MethodGet, "/api/containers/update-modes", nil))
	if got := rec.Body.String(); !strings.Contains(got, `"targets":[]`) {
		t.Fatalf("空表应返回空数组: %s", got)
	}
}
