package api

import (
	"net/http"
	"strings"
)

// GatewayPrefixHandler 适配飞牛统一网关。网关转发请求时会保留 /app/<appname>
// 前缀（例如 /app/Autodocker/api/stats），而主路由只认识 /api/stats。
// 这里负责剥掉前缀；网关若已剥掉前缀、或本地调试直接打在 Socket 上，也照常放行。
// 访问裸前缀 /app/Autodocker 时重定向到带尾斜杠的地址：页面里的相对资源与接口
// 都以当前目录为基准，少了尾斜杠会解析到上一级。
func GatewayPrefixHandler(next http.Handler, prefix string) http.Handler {
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	if prefix == "" || prefix == "/" {
		return next
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if path == prefix {
			target := prefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		if !strings.HasPrefix(path, prefix+"/") {
			next.ServeHTTP(w, r)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = strings.TrimPrefix(path, prefix)
		if r2.URL.Path == "" {
			r2.URL.Path = "/"
		}
		// Path 已解码，RawPath 若还保留带前缀的原值会与 Path 对不上，一并清掉。
		r2.URL.RawPath = ""
		next.ServeHTTP(w, r2)
	})
}
