package notify

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/haihaipypy/autodocker/internal/model"
	"github.com/haihaipypy/autodocker/internal/notify/dingtalk"
	"github.com/haihaipypy/autodocker/internal/notify/feishu"
	"github.com/haihaipypy/autodocker/internal/notify/telegram"
	"github.com/haihaipypy/autodocker/internal/store"
)

// quietService 造一个只带 logger 的 Service，刻意不装配 store / updater / 渠道客户端。
//
// 这是有意为之：测试消息上的回调不关联任何通知，必须在碰数据库**之前**就被受理。
// 一旦有人把 ActionTest 分支挪到 GetNotification 后面，下面这些测试立刻会因为
// nil store 而 panic —— 正好把这类回归卡死在提交前。
func quietService() *Service {
	return &Service{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		dg:  dingtalk.New(dingtalk.Config{}),
		// 与 New 保持一致：开关默认全开，用户关掉的渠道由 ApplyNotifyEnabled 覆盖。
		enabled: map[model.Channel]bool{
			model.ChannelFeishu:   true,
			model.ChannelTelegram: true,
			model.ChannelDingTalk: true,
		},
	}
}

func TestHandleCardActionAcceptsTestCallback(t *testing.T) {
	s := quietService()

	toast, card := s.HandleCardAction(context.Background(), feishu.CardValue{Action: feishu.ActionTest})
	if toast == "" {
		t.Fatal("测试回调应返回一句 toast 反馈，否则群里点了没有任何提示")
	}
	if card == nil {
		t.Fatal("测试回调应返回回执卡片，让群里看到这一下点击真的生效了")
	}

	at, action, ch, count := s.CallbackState()
	if count != 1 {
		t.Fatalf("回调计数应为 1，得到 %d", count)
	}
	if action != feishu.ActionTest {
		t.Fatalf("记录的 action 应为 %q，得到 %q", feishu.ActionTest, action)
	}
	if ch != model.ChannelFeishu {
		t.Fatalf("应记录为飞书渠道，得到 %q", ch)
	}
	if at.IsZero() || time.Since(at) > time.Minute {
		t.Fatalf("回调时间戳不合理: %v", at)
	}
}

// Telegram 的测试按钮走另一条回调路径，同样必须在查库之前受理。
func TestHandleCallbackAcceptsTelegramTest(t *testing.T) {
	s := quietService()

	toast, msg := s.HandleCallback(context.Background(), telegram.CallbackValue{Action: telegram.ActionTest}, "123", 45)
	if toast == "" {
		t.Fatal("Telegram 测试回调应返回 toast，否则客户端按钮会一直转圈")
	}
	if msg == nil {
		t.Fatal("Telegram 测试回调应返回回执消息，原地替换掉带按钮的那条")
	}

	at, action, ch, count := s.CallbackState()
	if count != 1 || action != telegram.ActionTest || ch != model.ChannelTelegram {
		t.Fatalf("回调状态不符：count=%d action=%q channel=%q", count, action, ch)
	}
	if at.IsZero() {
		t.Fatal("回调时间戳不应为零值")
	}
}

// 设置页靠「有没有回调时间」区分「从未验证过」与「已验证」，初始必须是零值。
func TestCallbackStateZeroBeforeAnyCallback(t *testing.T) {
	at, action, ch, count := quietService().CallbackState()
	if !at.IsZero() || action != "" || ch != "" || count != 0 {
		t.Fatalf("初始状态应为零值，得到 %v / %q / %q / %d", at, action, ch, count)
	}
}

// 三个渠道的动作字符串必须完全一致：按钮里存的、落地时判断的，是同一批字面量。
// 任何一处改名却没同步，都会表现成「点了按钮提示未知操作」。
func TestActionConstantsAligned(t *testing.T) {
	pairs := []struct{ name, a, b string }{
		{"update", ActionUpdate, feishu.ActionUpdate},
		{"ignore", ActionIgnore, feishu.ActionIgnore},
		{"snooze", ActionSnooze, feishu.ActionSnooze},
		{"test", ActionTest, feishu.ActionTest},
	}
	for _, p := range pairs {
		if p.a != p.b {
			t.Fatalf("%s 动作常量与飞书不一致: %q vs %q", p.name, p.a, p.b)
		}
	}
	tgPairs := []struct{ name, a, b string }{
		{"update", ActionUpdate, telegram.ActionUpdate},
		{"ignore", ActionIgnore, telegram.ActionIgnore},
		{"snooze", ActionSnooze, telegram.ActionSnooze},
		{"test", ActionTest, telegram.ActionTest},
	}
	for _, p := range tgPairs {
		if p.a != p.b {
			t.Fatalf("%s 动作常量与 Telegram 不一致: %q vs %q", p.name, p.a, p.b)
		}
	}
}

// 显式选了某个渠道、但它没配好时，不能偷偷换成另一个 —— 那会让用户
// 明明选了 Telegram 却收到飞书消息，比收不到更让人困惑。
func TestEffectiveChannelRespectsSelection(t *testing.T) {
	s := quietService()
	s.fs = feishu.New(feishu.Config{AppID: "cli_x", AppSecret: "secret"})
	s.tg = telegram.New(telegram.Config{})

	s.ApplyChannel(string(model.ChannelTelegram))
	if got := s.EffectiveChannel(); got != "" {
		t.Fatalf("选了 Telegram 但没填 token 时应为空，得到 %q", got)
	}

	s.ApplyChannel(string(model.ChannelFeishu))
	if got := s.EffectiveChannel(); got != model.ChannelFeishu {
		t.Fatalf("飞书已配好且被选中时应返回 feishu，得到 %q", got)
	}

	// 未指定渠道时沿用历史行为：飞书优先
	s.ApplyChannel("")
	if got := s.EffectiveChannel(); got != model.ChannelFeishu {
		t.Fatalf("未指定渠道时应回落到飞书，得到 %q", got)
	}
}

// 两个渠道都填全了就应该都算「就绪」，一条提醒两边都发。
// 用户把两个渠道都配好了，只发其中一个会让人以为另一个坏掉了。
func TestReadyChannelsIncludesBoth(t *testing.T) {
	s := quietService()
	s.fs = feishu.New(feishu.Config{AppID: "cli_x", AppSecret: "secret", ChatID: "oc_x"})
	s.tg = telegram.New(telegram.Config{Token: "123:abc", ChatID: "-100123"})

	got := s.readyChannels()
	if len(got) != 2 || got[0] != model.ChannelFeishu || got[1] != model.ChannelTelegram {
		t.Fatalf("两个渠道都配好时应都就绪（飞书在前），得到 %v", got)
	}
}

// 凭据填了但没填接收会话，消息发不到任何地方，不能算就绪。
func TestReadyChannelsSkipsEmptyChatID(t *testing.T) {
	s := quietService()
	s.fs = feishu.New(feishu.Config{AppID: "cli_x", AppSecret: "secret"}) // 没有 ChatID
	s.tg = telegram.New(telegram.Config{Token: "123:abc", ChatID: "-100123"})

	got := s.readyChannels()
	if len(got) != 1 || got[0] != model.ChannelTelegram {
		t.Fatalf("飞书缺 chat_id 时不应就绪，得到 %v", got)
	}
}

// Notify 要把投递坐标填进 Deliveries，而不是只回一个主投递。
// 用假的 Bot API 顶替真接口，验证「发出去」和「记下来」是同一次调用完成的。
func TestNotifyRecordsDelivery(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			hits++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":456,"date":1700000000}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	s := quietService()
	s.tg = telegram.New(telegram.Config{Token: "123:abc", ChatID: "-100123", APIBase: srv.URL})
	s.fs = feishu.New(feishu.Config{}) // 未配置，不参与

	n := &model.Notification{ImageRef: "demo/app:1.0", LatestTag: "1.1", Kind: model.NotifNewTag}
	msgID, err := s.Notify(context.Background(), n)
	if err != nil {
		t.Fatalf("推送失败: %v", err)
	}
	if hits != 1 {
		t.Fatalf("应调用一次 sendMessage，实际 %d 次", hits)
	}
	if msgID != "456" {
		t.Fatalf("返回的消息 ID 应为 456，得到 %q", msgID)
	}
	if len(n.Deliveries) != 1 || n.Deliveries[0].Channel != model.ChannelTelegram {
		t.Fatalf("投递记录不对: %+v", n.Deliveries)
	}
	if n.Deliveries[0].ChatRef != "-100123" || n.Deliveries[0].MessageID != "456" {
		t.Fatalf("投递坐标不对: %+v", n.Deliveries[0])
	}
	if n.Channel != model.ChannelTelegram || n.ChatRef != "-100123" {
		t.Fatalf("主投递应同步为 Telegram，得到 %q / %q", n.Channel, n.ChatRef)
	}
}

// 一个渠道挂了不能连累另一个：两边都配了却只收到一条，也比一条都没收到强。
func TestNotifySurvivesOneChannelFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"ok":false,"description":"boom"}`))
	}))
	defer srv.Close()

	s := quietService()
	s.tg = telegram.New(telegram.Config{Token: "123:abc", ChatID: "-100123", APIBase: srv.URL})
	s.fs = feishu.New(feishu.Config{}) // 未配置

	n := &model.Notification{ImageRef: "demo/app:1.0", LatestTag: "1.1", Kind: model.NotifNewTag}
	if _, err := s.Notify(context.Background(), n); err == nil {
		t.Fatal("唯一渠道失败时应返回错误，否则扫描器会把失败当成功记进日志")
	}
	if len(n.Deliveries) != 0 {
		t.Fatalf("失败时不应产生投递记录，得到 %+v", n.Deliveries)
	}
}

// 老库的通知没有 Deliveries，更新完成后仍要能改得动那唯一一条消息。
func TestDeliveryTargetsFallsBackToPrimary(t *testing.T) {
	s := quietService()

	old := &model.Notification{Channel: model.ChannelFeishu, ChatRef: "oc_x", MessageID: "om_1"}
	got := s.deliveryTargets(old)
	if len(got) != 1 || got[0].MessageID != "om_1" || got[0].Channel != model.ChannelFeishu {
		t.Fatalf("老数据应退回主投递，得到 %+v", got)
	}

	none := &model.Notification{}
	if got := s.deliveryTargets(none); got != nil {
		t.Fatalf("既无投递列表也无主投递时应返回 nil，得到 %+v", got)
	}
}

// 关掉的渠道不再推新提醒，但配置一个字节都不动。
// 用户关开关的意图是「先别发」，不是「删掉我的凭据」。
func TestReadyChannelsRespectsSwitch(t *testing.T) {
	s := quietService()
	s.fs = feishu.New(feishu.Config{AppID: "cli_x", AppSecret: "secret", ChatID: "oc_x"})
	s.tg = telegram.New(telegram.Config{Token: "123:abc", ChatID: "-100123"})

	s.ApplyNotifyEnabled(true, false, false, false)
	got := s.readyChannels()
	if len(got) != 1 || got[0] != model.ChannelFeishu {
		t.Fatalf("Telegram 关掉后只该剩飞书，得到 %v", got)
	}
	// 关掉不等于清空：凭据还在，重新打开要能立刻恢复
	if !s.tg.Configured() {
		t.Fatal("关开关不该清掉凭据")
	}

	s.ApplyNotifyEnabled(false, false, false, false)
	if got := s.readyChannels(); len(got) != 0 {
		t.Fatalf("全关后不该有任何渠道就绪，得到 %v", got)
	}
}

// 卡片 ID 里编着通知 ID。
//
// 钉钉的按钮回传参数由卡片模板定义，没有地方能像飞书那样把 nid 塞进按钮 value，
// 所以只能靠卡片实例 ID 反查是哪条通知 —— 解析错就会更新到别的容器。
func TestOutTrackIDRoundTrip(t *testing.T) {
	if got := parseOutTrackID(outTrackID(42)); got != 42 {
		t.Fatalf("往返后得到 %d，期望 42", got)
	}
	bad := []string{"", "ad-", "ad-x-1", "xx-42-1", "ad-0-1", "ad-42"}
	for _, s := range bad {
		if got := parseOutTrackID(s); got != 0 {
			t.Errorf("%q 应解析为 0（不能误判成某条通知），得到 %d", s, got)
		}
	}
}

// 同一秒内连推两条同一通知，卡片 ID 也不能撞 ——
// 钉钉按 outTrackId 唯一标识一张卡，撞了第二条就投放不进去。
func TestOutTrackIDUnique(t *testing.T) {
	a, b := outTrackID(7), outTrackID(7)
	if a == b {
		t.Fatalf("两次生成的卡片 ID 相同：%s", a)
	}
}

// 会话列表落在 settings 表里，重启后还能读出来。
//
// 用真库而不是假实现：这里要钉死的恰恰是「序列化 + 写库 + 再读出来」这条链，
// fake 掉就等于没测。
func TestDingTalkChatStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("开库失败：%v", err)
	}
	want := []dingtalk.ChatInfo{
		{ID: "cid-b", Title: "运维群", LastAt: time.Now().Truncate(time.Second)},
		{ID: "cid-a", Title: "", LastAt: time.Now().Add(-time.Hour).Truncate(time.Second)},
	}
	dingtalkChatStore{st: st}.SaveChats(want)
	st.Close()

	// 重开一个 = 服务重启后重新连库
	st2, err := store.Open(path)
	if err != nil {
		t.Fatalf("重开库失败：%v", err)
	}
	defer st2.Close()

	got := dingtalkChatStore{st: st2}.LoadChats()
	if len(got) != len(want) {
		t.Fatalf("读回 %d 条，期望 %d 条：%+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Title != want[i].Title ||
			!got[i].LastAt.Equal(want[i].LastAt) {
			t.Fatalf("第 %d 条对不上：得 %+v，期望 %+v", i, got[i], want[i])
		}
	}
}

// 存坏了 / 没有 st 都不能 panic —— 这份数据随时能靠再 @ 一次机器人重建。
func TestDingTalkChatStoreToleratesBadData(t *testing.T) {
	if got := (dingtalkChatStore{}).LoadChats(); got != nil {
		t.Fatalf("没有 store 时应返回 nil，实得 %+v", got)
	}
	(dingtalkChatStore{}).SaveChats([]dingtalk.ChatInfo{{ID: "x"}}) // 不该 panic

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("开库失败：%v", err)
	}
	defer st.Close()
	if err := st.SetSetting(settingDingTalkChats, "{不是 JSON"); err != nil {
		t.Fatalf("写坏数据失败：%v", err)
	}
	if got := (dingtalkChatStore{st: st}).LoadChats(); got != nil {
		t.Fatalf("坏数据应忽略，实得 %+v", got)
	}
}

// New 必须把会话存储接上，否则落盘了也等于没读回来。
//
// 这条测试是「服务启动 → 设置页能选到上次记下的群」这条用户可见链路的唯一保障：
// 中间任何一环（New 忘了 attach、Attach 忘了 Load）都只会在装包重启后表现为
// 「读取会话又是空的」，本地跑起来完全正常。
func TestNewLoadsPersistedDingTalkChats(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("开库失败：%v", err)
	}
	defer st.Close()

	raw := `[{"id":"cid-x","title":"运维群","last_at":"2026-10-01T10:00:00Z"}]`
	if err := st.SetSetting(settingDingTalkChats, raw); err != nil {
		t.Fatalf("写库失败：%v", err)
	}

	svc := New(context.Background(), nil, st, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	got := svc.DingTalkChats()
	if len(got) != 1 || got[0].ID != "cid-x" || got[0].Title != "运维群" {
		t.Fatalf("启动后没把上次记下的会话读回来：%+v", got)
	}
}

// 外部推送：渠道怎么选。
//
// 指名要某个渠道而它没就绪时必须报错，绝不能"发到别的渠道"凑数 ——
// 调用方收到 ok 就会以为消息进了它想去的那个群。
func TestResolvePushChannel(t *testing.T) {
	all := []model.Channel{model.ChannelFeishu, model.ChannelTelegram}

	cases := []struct {
		want    string
		ready   []model.Channel
		expect  []model.Channel
		wantErr bool
	}{
		{"", all, all, false},
		{"all", all, all, false},
		{"ALL", all, all, false},
		{"feishu", all, []model.Channel{model.ChannelFeishu}, false},
		{"FEISHU", all, []model.Channel{model.ChannelFeishu}, false},
		{" feishu ", all, []model.Channel{model.ChannelFeishu}, false},
		{"all", nil, nil, true},    // 一个渠道都没配
		{"wecom", all, nil, true},  // 认得这个渠道，但它没就绪
		{"wechat", all, nil, true}, // 根本不认识
		{"smtp", all, nil, true},
	}
	for _, c := range cases {
		got, err := resolvePushChannel(c.want, c.ready)
		if c.wantErr {
			if err == nil {
				t.Errorf("resolvePushChannel(%q) 应当报错，却返回 %v", c.want, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolvePushChannel(%q) 不该报错：%v", c.want, err)
			continue
		}
		if len(got) != len(c.expect) {
			t.Errorf("resolvePushChannel(%q) = %v，期望 %v", c.want, got, c.expect)
			continue
		}
		for i := range got {
			if got[i] != c.expect[i] {
				t.Errorf("resolvePushChannel(%q) = %v，期望 %v", c.want, got, c.expect)
				break
			}
		}
	}
}

// 各渠道的排版：标题与正文只填一个时不能留下空行或光秃秃的标记。
func TestPushMessageLayout(t *testing.T) {
	if got := plainMessage("标题", "正文"); got != "标题\n正文" {
		t.Errorf("纯文本 = %q", got)
	}
	if got := plainMessage("", "正文"); got != "正文" {
		t.Errorf("没有标题时不该留空行，得到 %q", got)
	}
	if got := plainMessage("标题", ""); got != "标题" {
		t.Errorf("没有正文时只发标题，得到 %q", got)
	}

	// Telegram 走 HTML parse_mode，正文里出现尖括号会让接口 400。
	got := htmlMessage("a<b", "x & y <z>")
	if strings.Contains(got, "<z>") || strings.Contains(got, "x & y") {
		t.Errorf("HTML 正文没转义: %q", got)
	}
	if !strings.Contains(got, "&lt;z&gt;") || !strings.Contains(got, "&amp;") {
		t.Errorf("HTML 转义不对: %q", got)
	}
	if !strings.Contains(got, "<b>a&lt;b</b>") {
		t.Errorf("标题应加粗并转义: %q", got)
	}

	if got := markdownMessage("标题", "正文"); got != "### 标题\n正文" {
		t.Errorf("企业微信 markdown = %q", got)
	}
	if got := markdownMessage("", "正文"); got != "正文" {
		t.Errorf("没有标题时不该带 ###，得到 %q", got)
	}
}

// 每日汇总的第一道门：非 daily 策略必须直接返回，连账本都不碰。
// 用 nil store 放大这一点 —— 一旦有人把策略判断挪到读库之后，这里立刻 panic。
func TestPushAutoDailySummarySkipsWhenNotDaily(t *testing.T) {
	for _, policy := range []model.AutoNotifyPolicy{
		model.AutoNotifyAlways, model.AutoNotifyNever, "",
	} {
		s := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		s.SetAutoNotifyPolicy(func() model.AutoNotifyPolicy { return policy })
		// st 为 nil：只要真的往下走到读账本就会 panic。
		s.PushAutoDailySummary(context.Background())
	}
}

// 日报文案必须把「哪一天」「从几点到几点」写死，别让用户自己猜时间；
// 但无更新的空回执不写统计口径说明，保持简洁。
func TestBuildDailyReportStatesWindowAndScope(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 5, 37, 0, time.Local)

	// 首次运行退回 24 小时前，区间两端都要带完整日期：跨天时只写时间看不懂。
	title, body, card := buildDailyReport(now, now.Add(-24*time.Hour), nil)
	if !strings.Contains(title, "12-10 09:05") {
		t.Errorf("空回执标题应带推送时刻，实际 %q", title)
	}
	for _, want := range []string{
		"2026-12-09 09:05 至 2026-12-10 09:05",
		"本区间内没有容器被自动更新",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("空回执正文缺少 %q，实际:\n%s", want, body)
		}
	}
	// 空回执不写口径说明：一句区间 + 一句「没有更新」就够，别把用户看不懂的
	// 统计口径甩给他。有更新的分支不受影响。
	for _, unwanted := range []string{"口径", "每天只在设定时刻推一条", "手动确认"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("空回执正文不该出现 %q，实际:\n%s", unwanted, body)
		}
	}
	// 秒不该漏出来：区间只精确到分钟。
	if strings.Contains(body, "09:05:37") {
		t.Errorf("区间应只精确到分钟，实际:\n%s", body)
	}
	if m, ok := card.(map[string]any); !ok || m["schema"] != "2.0" {
		t.Errorf("飞书空回执应是卡片 2.0，实际 %+v", card)
	}

	events := []store.AutoNotifyEvent{
		{At: time.Date(2026, 12, 10, 8, 30, 0, 0, time.Local), Detail: "web：1.2.3 → 1.2.4，更新成功", NodeName: "node-b"},
		{At: time.Date(2026, 12, 10, 8, 20, 0, 0, time.Local), Detail: "trackferry：2.0 → 2.1，更新成功"},
		{At: time.Date(2026, 12, 10, 8, 25, 0, 0, time.Local), Detail: "iptv：3.0 → 3.1，更新成功", NodeName: "node-a"},
		{At: time.Date(2026, 12, 10, 8, 40, 0, 0, time.Local), Detail: "1panel：4.0 → 4.1，更新成功", NodeName: "node-a"},
	}
	title, body, card = buildDailyReport(now, now.Add(-time.Hour), events)
	if !strings.Contains(title, "（4 项）") {
		t.Errorf("汇总标题应带项数，实际 %q", title)
	}
	if !strings.HasPrefix(body, "统计区间：2026-12-10 08:05 至 2026-12-10 09:05") {
		t.Errorf("汇总正文首行应是统计区间，实际:\n%s", body)
	}
	// Hub 与各节点必须分开成组，顺序固定 Hub → 节点按名称排序。
	hub := strings.Index(body, "🖥️ Hub（本机）")
	na := strings.Index(body, "🌐 节点 · node-a")
	nb := strings.Index(body, "🌐 节点 · node-b")
	if hub < 0 || na < 0 || nb < 0 || !(hub < na && na < nb) {
		t.Errorf("分组顺序不对（Hub → node-a → node-b），实际:\n%s", body)
	}
	if strings.Contains(body[:na], "node-a") || strings.Contains(body[na:nb], "web：1.2.3") {
		t.Errorf("Hub 与节点明细混在一起了，实际:\n%s", body)
	}
	if !strings.Contains(body, "08:30 ✅ web：1.2.3 → 1.2.4") {
		t.Errorf("汇总正文应带明细，实际:\n%s", body)
	}
	if !strings.Contains(body, dailyReportDivider) {
		t.Errorf("分组之间应有分隔线，实际:\n%s", body)
	}

	// 飞书卡片：Hub 蓝色、节点橙色、版本绿色、组间分隔线都要齐。
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(card); err != nil {
		t.Fatal(err)
	}
	cardText := buf.String()
	for _, want := range []string{"<font color='blue'>Hub（本机）</font>",
		"<font color='orange'>node-a</font>", "<font color='green'>1.2.4</font>", `"tag":"hr"`} {
		if !strings.Contains(cardText, want) {
			t.Errorf("飞书日报卡片缺少 %q，实际:\n%s", want, cardText)
		}
	}
}

// 升级前流水把节点名拼在明细前缀里，新版日报仍要把它们分到对应节点组，
// 不能混进 Hub。
func TestBuildDailyReportReadsLegacyNodePrefix(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 5, 0, 0, time.Local)
	events := []store.AutoNotifyEvent{
		{At: now.Add(-time.Hour), Detail: "node-a · web：1.0 → 1.1，更新成功"},
		{At: now.Add(-30 * time.Minute), Detail: "trackferry：2.0 → 2.1，更新成功"},
	}
	_, body, _ := buildDailyReport(now, now.Add(-2*time.Hour), events)
	hub := strings.Index(body, "🖥️ Hub（本机）")
	na := strings.Index(body, "🌐 节点 · node-a")
	if hub < 0 || na < 0 || hub > na {
		t.Fatalf("老流水未按节点分组，实际:\n%s", body)
	}
	if strings.Contains(body[hub:na], "node-a") || !strings.Contains(body[na:], "08:05 ✅ web：1.0 → 1.1") {
		t.Fatalf("老流水的节点前缀应拆掉并归到节点组，实际:\n%s", body)
	}
}

// 升级兼容：2.3.8 及更早写的是 auto_summary_receipt_day（只记空回执），
// 新代码只认 auto_summary_sent_day 的话，老用户升级当天会再收到第二条。
func TestSummarySentDayReadsLegacyKey(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "sent.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	s := &Service{st: st, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	if err := st.SetSetting(settingAutoSummarySentDayLegacy, "2026-12-10"); err != nil {
		t.Fatal(err)
	}
	if got := s.summarySentDay(); got != "2026-12-10" {
		t.Errorf("应能读到老键的值，实际 %q", got)
	}

	if err := st.SetSetting(settingAutoSummarySentDay, "2026-12-11"); err != nil {
		t.Fatal(err)
	}
	if got := s.summarySentDay(); got != "2026-12-11" {
		t.Errorf("新键应优先，实际 %q", got)
	}
}

// 即时自动更新通知要和日报同一套排版：emoji、分隔线、时间、节点、镜像，
// 且不重复标题里的长句。失败通知保留原始原因。
func TestBuildAutoResultPushMatchesDailyStyle(t *testing.T) {
	n := &model.Notification{
		ContainerName: "freellmapi-freellmapi-1",
		ImageRef:      "ghcr.io/tashfeenahmed/freellmapi:latest",
		LocalTag:      "3.1",
		LatestTag:     "3.2",
	}

	ok := buildAutoResultPush(n, "1panel", true, "")
	if !strings.HasPrefix(ok.Title, "✅ 自动更新完成 · ") {
		t.Errorf("成功标题应简短且带状态，实际 %q", ok.Title)
	}
	for _, want := range []string{
		"🕒 ", "（本机时间）", dailyReportDivider,
		"🌐 节点 · 1panel", "✅ freellmapi-freellmapi-1：3.1 → 3.2",
		"🐳 镜像：ghcr.io/tashfeenahmed/freellmapi:latest",
		"原有挂载、端口与网络配置保持不变",
	} {
		if !strings.Contains(ok.Body, want) {
			t.Errorf("通用正文缺少 %q，实际:\n%s", want, ok.Body)
		}
	}
	if strings.Contains(ok.Body, "节点 1panel 上的容器") {
		t.Errorf("不该再用长句重复标题内容，实际:\n%s", ok.Body)
	}

	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(ok.FeishuCard); err != nil {
		t.Fatal(err)
	}
	cardText := buf.String()
	for _, want := range []string{
		`"schema":"2.0"`, `"template":"green"`,
		"<font color='orange'>1panel</font>", "<font color='grey'>3.1</font>",
		"<font color='green'>3.2</font>", "🐳 镜像：", `"tag":"hr"`,
	} {
		if !strings.Contains(cardText, want) {
			t.Errorf("飞书即时通知卡片缺少 %q，实际:\n%s", want, cardText)
		}
	}

	// Hub 本机成功：节点区应显示 Hub（本机）蓝色。
	local := buildAutoResultPush(n, "", false, "")
	if !strings.Contains(local.Body, "🖥️ Hub（本机）") || strings.Contains(local.Body, "1panel") {
		t.Errorf("本机通知不该带节点名，实际:\n%s", local.Body)
	}
	if !strings.Contains(encodeCard(t, local.FeishuCard), "<font color='blue'>Hub（本机）</font>") {
		t.Errorf("本机飞书卡片应为蓝色 Hub 标题")
	}

	// 失败通知：红色卡片 + 原始原因，不丢错误信息。
	fail := buildAutoResultPush(n, "1panel", true, "读取拉取进度失败: context deadline exceeded")
	if !strings.HasPrefix(fail.Title, "❌ 自动更新失败 · ") ||
		!strings.Contains(fail.Body, "读取拉取进度失败: context deadline exceeded") {
		t.Errorf("失败通知标题或原因不对，实际:\n%s\n%s", fail.Title, fail.Body)
	}
	failCard := encodeCard(t, fail.FeishuCard)
	if !strings.Contains(failCard, `"template":"red"`) ||
		!strings.Contains(failCard, "读取拉取进度失败: context deadline exceeded") {
		t.Errorf("失败飞书卡片应为红色且带原因，实际:\n%s", failCard)
	}
}

func encodeCard(t *testing.T, card any) string {
	t.Helper()
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(card); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}
