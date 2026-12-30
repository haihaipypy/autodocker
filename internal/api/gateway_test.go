package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// 飞牛统一网关转发时会保留 /app/Autodocker 前缀。这里验证剥离逻辑：
// - 裸前缀重定向到带尾斜杠，保证页面相对资源与接口路径解析正确
// - 带前缀的请求剥掉前缀后交给主路由
// - 网关已剥前缀、或直连 Socket 的请求原样放行
// - 前缀相近但不相同的路径不能被误剥
func TestGatewayPrefixHandler(t *testing.T) {
	const prefix = "/app/Autodocker"

	var gotPath string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	})
	h := GatewayPrefixHandler(next, prefix+"/") // 尾斜杠也应被规范化

	cases := []struct {
		name       string
		target     string
		wantPath   string
		wantStatus int
		wantLoc    string
	}{
		{"剥掉前缀", "/app/Autodocker/api/stats", "/api/stats", http.StatusOK, ""},
		{"根路径", "/app/Autodocker/", "/", http.StatusOK, ""},
		{"静态资源", "/app/Autodocker/style.css", "/style.css", http.StatusOK, ""},
		{"裸前缀重定向", "/app/Autodocker", "", http.StatusFound, "/app/Autodocker/"},
		{"裸前缀保留查询串", "/app/Autodocker?tab=containers", "", http.StatusFound, "/app/Autodocker/?tab=containers"},
		{"未带前缀原样放行", "/api/stats", "/api/stats", http.StatusOK, ""},
		{"相近前缀不误剥", "/app/Autodocker2/api/stats", "/app/Autodocker2/api/stats", http.StatusOK, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotPath = ""
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, c.target, nil)
			h.ServeHTTP(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d", rec.Code, c.wantStatus)
			}
			if c.wantLoc != "" {
				if loc := rec.Header().Get("Location"); loc != c.wantLoc {
					t.Errorf("Location = %q，期望 %q", loc, c.wantLoc)
				}
				return
			}
			if gotPath != c.wantPath {
				t.Errorf("下游路径 = %q，期望 %q", gotPath, c.wantPath)
			}
		})
	}
}

func TestGatewayPrefixHandlerEmptyPrefix(t *testing.T) {
	var gotPath string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
	})
	GatewayPrefixHandler(next, "/").ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/stats", nil))
	if gotPath != "/api/stats" {
		t.Errorf("空前缀应原样放行，实际 %q", gotPath)
	}
}
