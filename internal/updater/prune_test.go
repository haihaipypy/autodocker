package updater

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/haihaipypy/autodocker/internal/dockerx"
)

// 假 Docker：三份响应都在一个 handler 里按路径分派。
// 记下有没有真的发出删除请求 —— 这个用例要验的就是「该删的删、不该删的别碰」。
type pruneEnv struct {
	mu        sync.Mutex
	deleted   []string
	removeErr bool
}

func newPruneDocker(t *testing.T, env *pruneEnv, newImage string, others []map[string]any) *dockerx.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/containers/json"):
			list := others
			_ = json.NewEncoder(w).Encode(list)

		case strings.HasPrefix(r.URL.Path, "/containers/"):
			// 新容器的 inspect：只用得上 Image 一个字段
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id":         "new",
				"Name":       "/trek",
				"Config":     map[string]any{"Image": "maptiler/trek:0.9.3"},
				"HostConfig": map[string]any{},
				"State":      map[string]any{"Running": true, "Status": "running"},
				"Image":      newImage,
			})

		case r.URL.Path == "/images/json":
			// imageIDForRef 会查一次本地镜像列表。默认给空 ——
			// 「按引用也查不到」正是「拿不到新镜像编号」那条用例要的现场。
			_ = json.NewEncoder(w).Encode([]map[string]any{})

		case strings.HasPrefix(r.URL.Path, "/images/"):
			env.mu.Lock()
			env.deleted = append(env.deleted, strings.TrimPrefix(r.URL.Path, "/images/"))
			bad := env.removeErr
			env.mu.Unlock()
			if bad {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"message":"image is being used by another container"}`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Deleted": "sha256:old"}})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	dk, err := dockerx.New(srv.URL)
	if err != nil {
		t.Fatalf("构造客户端失败: %v", err)
	}
	return dk
}

func (e *pruneEnv) removed() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.deleted...)
}

// 确认成功、且全机器没有容器再用它 → 删掉。
func TestPruneOldImageRemovesUnused(t *testing.T) {
	env := &pruneEnv{}
	u := &Updater{dk: newPruneDocker(t, env, "sha256:new", nil)}

	var logs []string
	u.pruneReplacedImage(context.Background(), "sha256:old", "new", "maptiler/trek:0.9.3",
		func(f string, a ...any) { logs = append(logs, f) })

	got := env.removed()
	if len(got) != 1 || !strings.HasPrefix(got[0], "sha256:old") {
		t.Fatalf("应该删一次旧镜像，实际请求：%v（日志 %v）", got, logs)
	}
}

// 还有别的容器（哪怕已停止）引用旧镜像 → 一个字节都不动。
//
// 这条兜住了两种现场：保留旧容器（KEEP_OLD_CONTAINER）时备份容器仍引用旧镜像；
// 同一个基础镜像被多个容器共用时，删了别人下次重启就起不来。
func TestPruneOldImageKeepsWhenStillReferenced(t *testing.T) {
	env := &pruneEnv{}
	u := &Updater{dk: newPruneDocker(t, env, "sha256:new", []map[string]any{
		{"Id": "bbb", "Names": []string{"/trek-old-20260101"}, "ImageID": "sha256:old", "State": "exited"},
	})}

	var logs []string
	u.pruneReplacedImage(context.Background(), "sha256:old", "new", "maptiler/trek:0.9.3",
		func(f string, a ...any) { logs = append(logs, f) })

	if got := env.removed(); len(got) != 0 {
		t.Fatalf("旧镜像仍被容器引用时不能删，实际请求：%v", got)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "仍被容器") {
		t.Errorf("应该记一行「仍被容器使用」，实际日志 %v", logs)
	}
}

// 新旧是同一个镜像 → 什么都不做。
//
// 这一条防的是最坏的一种误判：容器本来就在目标镜像上（历史数据没写回状态），
// 若按「引用」而不是「镜像编号」判断，会把正在用的镜像删掉。
func TestPruneOldImageSkipsSameImage(t *testing.T) {
	env := &pruneEnv{}
	u := &Updater{dk: newPruneDocker(t, env, "sha256:same", nil)}

	u.pruneReplacedImage(context.Background(), "sha256:same", "new", "maptiler/trek:0.9.3",
		func(string, ...any) {})

	if got := env.removed(); len(got) != 0 {
		t.Fatalf("新旧同一镜像时不该删任何东西，实际请求：%v", got)
	}
}

// 删除被 Docker 拒绝（镜像还在被用，或者层被共享）→ 只记日志，不报错。
func TestPruneOldImageToleratesRemoveFailure(t *testing.T) {
	env := &pruneEnv{removeErr: true}
	u := &Updater{dk: newPruneDocker(t, env, "sha256:new", nil)}

	var logs []string
	u.pruneReplacedImage(context.Background(), "sha256:old", "new", "maptiler/trek:0.9.3",
		func(f string, a ...any) { logs = append(logs, f) })

	if got := env.removed(); len(got) != 1 {
		t.Fatalf("删除请求应该发出去一次，实际：%v", got)
	}
	found := false
	for _, l := range logs {
		if strings.Contains(l, "未能删除") {
			found = true
		}
	}
	if !found {
		t.Errorf("删除失败要留一行能照着处理的日志，实际 %v", logs)
	}
}

// 拿不到新容器的镜像编号时不删：这时无法确认「换下去了」这件事。
func TestPruneOldImageSkipsWhenNewImageUnknown(t *testing.T) {
	env := &pruneEnv{}
	// newImage 给空串，模拟 inspect 里 Image 缺失、按引用也查不到
	u := &Updater{dk: newPruneDocker(t, env, "", nil)}

	u.pruneReplacedImage(context.Background(), "sha256:old", "new", "maptiler/trek:0.9.3",
		func(string, ...any) {})

	if got := env.removed(); len(got) != 0 {
		t.Fatalf("确认不了新镜像时不能删，实际请求：%v", got)
	}
}
