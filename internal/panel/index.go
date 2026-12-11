// Package panel 提供内置管理面板的静态资源。
//
// 与 workbuddy2api 的实现对齐：
//   - 页面在 /panel/，资源为独立的 app.js / mobile.css / mobile.js / favicon.svg；
//   - 页面本身不含密钥与业务数据，因此**故意不做鉴权**——浏览器地址栏无法带
//     Bearer 头，页面若先返回 401，前端弹密钥框的代码永远执行不到；真正的门在
//     /panel/api/* 每个接口上（见 internal/api/api.go 的 authorized）。
//   - 资源带短缓存 + ETag 语义由调用方决定；这里只设 Content-Type 与 nosniff。
//
// 本包只做静态资源，不 import internal/api（避免循环依赖）；路由由 api 包挂载。
package panel

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var indexHTML []byte

//go:embed app.js
var appJS []byte

//go:embed mobile.css
var mobileCSS []byte

//go:embed mobile.js
var mobileJS []byte

//go:embed favicon.svg
var faviconSVG []byte

// SecurityHeaders 给面板所有响应加基础安全头。
// 面板只加载同源的 3 个本地资源，不需要任何内联脚本与外部域。
func SecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy",
		"default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'")
}

func write(w http.ResponseWriter, r *http.Request, ct string, body []byte) {
	SecurityHeaders(w)
	w.Header().Set("Content-Type", ct)
	// 页面不缓存（版本随二进制变化），静态资源允许重验证。
	if ct == "text/html; charset=utf-8" {
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Index 返回面板页面。
func Index(w http.ResponseWriter, r *http.Request) {
	write(w, r, "text/html; charset=utf-8", indexHTML)
}

// Script 返回前端主脚本。
func Script(w http.ResponseWriter, r *http.Request) {
	write(w, r, "text/javascript; charset=utf-8", appJS)
}

// MobileCSS 返回移动端样式。
func MobileCSS(w http.ResponseWriter, r *http.Request) {
	write(w, r, "text/css; charset=utf-8", mobileCSS)
}

// MobileJS 返回移动端交互脚本。
func MobileJS(w http.ResponseWriter, r *http.Request) {
	write(w, r, "text/javascript; charset=utf-8", mobileJS)
}

// Favicon 返回站点图标（与侧栏品牌标记同图）。
func Favicon(w http.ResponseWriter, r *http.Request) {
	write(w, r, "image/svg+xml", faviconSVG)
}
