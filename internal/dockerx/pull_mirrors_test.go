package dockerx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// 模拟 Docker Engine 的拉取、打标签、删临时引用链路，
// 验证第一个加速源失败后会换第二个，并把镜像打回原引用。
func TestPullImageWithMirrorsFallback(t *testing.T) {
	var mu sync.Mutex
	var pulls []string
	var tags []string
	var deletes []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			from := r.URL.Query().Get("fromImage")
			pulls = append(pulls, from)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasPrefix(from, "m1.io/") {
				_, _ = w.Write([]byte(`{"status":"Pulling fs layer"}` + "\n" +
					`{"error":"layer download stalled"}` + "\n"))
				return
			}
			_, _ = w.Write([]byte(`{"status":"Download complete"}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/tag"):
			tags = append(tags, r.URL.RawQuery)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/images/"):
			deletes = append(deletes, r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	dk, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	err = dk.PullImageWithMirrors(context.Background(), "kid941005/hongguo-web:latest", PullOptions{
		Mirrors:    []string{"https://m1.io/", "http://m2.io"},
		StallLimit: 3 * time.Second,
		Logf: func(format string, args ...any) {
			lines = append(lines, format)
		},
	})
	if err != nil {
		t.Fatalf("第二个源应成功，实际 %v", err)
	}
	if len(pulls) != 2 || pulls[0] != "m1.io/kid941005/hongguo-web" || pulls[1] != "m2.io/kid941005/hongguo-web" {
		t.Fatalf("拉取顺序不对：%v", pulls)
	}
	if len(tags) != 1 || !strings.Contains(tags[0], "repo=kid941005%2Fhongguo-web") || !strings.Contains(tags[0], "tag=latest") {
		t.Fatalf("应打回原引用：%v", tags)
	}
	if len(deletes) != 1 || !strings.Contains(deletes[0], "m2.io/kid941005/hongguo-web") {
		t.Fatalf("应清理临时前缀引用：%v", deletes)
	}
	joined := strings.Join(lines, "|")
	if !strings.Contains(joined, "换下一个") {
		t.Fatalf("日志应写明换源：%s", joined)
	}
}

// 单段镜像名要补 library/，否则前缀式拉取会 404。
func TestPullImageWithMirrorsAddsLibrary(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/create"):
			got = r.URL.Query().Get("fromImage")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"Download complete"}` + "\n"))
		case strings.HasSuffix(r.URL.Path, "/tag"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	dk, _ := New(srv.URL)
	if err := dk.PullImageWithMirrors(context.Background(), "nginx:1.27", PullOptions{
		Mirrors: []string{"m1.io"}, StallLimit: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	if got != "m1.io/library/nginx" {
		t.Fatalf("fromImage = %q，期望 m1.io/library/nginx", got)
	}
}

// 非 Docker Hub 仓库不走公共加速站。
func TestPullImageWithMirrorsSkipsNonHub(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/create") {
			got = r.URL.Query().Get("fromImage")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"Download complete"}` + "\n"))
	}))
	defer srv.Close()
	dk, _ := New(srv.URL)
	if err := dk.PullImageWithMirrors(context.Background(), "ghcr.io/foo/bar:v1", PullOptions{
		Mirrors: []string{"m1.io"}, StallLimit: time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	if got != "ghcr.io/foo/bar" {
		t.Fatalf("非 Hub 镜像不应加前缀，实际 %q", got)
	}
}

// 单个源卡住不动时，StallLimit 到点就切下一个，不吊死在整段 PullTimeout 上。
func TestPullImageWithMirrorsStallSwitches(t *testing.T) {
	var mu sync.Mutex
	var pulls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/create") {
			from := r.URL.Query().Get("fromImage")
			mu.Lock()
			pulls = append(pulls, from)
			mu.Unlock()
			if strings.HasPrefix(from, "slow.io/") {
				<-r.Context().Done() // 模拟某层下载停滞，直到源超时被取消
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"Download complete"}` + "\n"))
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/tag"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	dk, _ := New(srv.URL)
	start := time.Now()
	err := dk.PullImageWithMirrors(context.Background(), "nginx:latest", PullOptions{
		Mirrors: []string{"slow.io", "fast.io"}, StallLimit: 120 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("快源应成功，实际 %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("停滞源没有及时切走：耗时 %v", time.Since(start))
	}
	if len(pulls) != 2 || pulls[1] != "fast.io/library/nginx" {
		t.Fatalf("应切到第二个源：%v", pulls)
	}
}

// 全部源失败时聚合各源原因，方便用户判断该换哪个源。
func TestPullImageWithMirrorsAllFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":"denied"}` + "\n"))
	}))
	defer srv.Close()
	dk, _ := New(srv.URL)
	err := dk.PullImageWithMirrors(context.Background(), "nginx:latest", PullOptions{
		Mirrors: []string{"m1.io", "m2.io"}, StallLimit: time.Second,
	})
	if err == nil {
		t.Fatal("应返回错误")
	}
	if !strings.Contains(err.Error(), "m1.io") || !strings.Contains(err.Error(), "m2.io") {
		t.Fatalf("错误应包含所有失败源：%v", err)
	}
}
