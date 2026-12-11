package api

import (
	"net/http"

	"github.com/rsfree/sophteam2api/internal/panel"
)

// 面板静态资源。与 workbuddy2api 对齐：
//   - 页面在 /panel/，资源拆成 app.js / mobile.css / mobile.js / favicon.svg；
//   - 页面本身**刻意不做鉴权**：页面是纯前端资源，不含密钥或业务数据；
//     前端靠弹窗索要 admin 密钥；页面若先返回 401，浏览器无法在地址栏带
//     Bearer 头，弹窗永远执行不到 —— 密码正确也进不去 UI；
//   - 真正的门在 /panel/api/* 每个数据接口上（逐个 authorized()），泄露面为零；
//   - 公网 /admin 已被 nginx 层 return 404 挡掉，只在回环端口与 SSH 隧道里可用。
//
// 静态资源直接由 internal/panel 包提供（同一个二进制 embed，零外部依赖）。
func (s *Server) panelPage(w http.ResponseWriter, r *http.Request) { panel.Index(w, r) }

// registerPanelStatic 挂载页面与资源。
// 注意：/panel/api/* 的模式更具体，由 registerCore 等按前缀注册，ServeMux 会优先匹配。
func (s *Server) registerPanelStatic(mux *http.ServeMux) {
	mux.HandleFunc("GET /panel", s.panelPage)
	mux.HandleFunc("GET /panel/{$}", s.panelPage)
	mux.HandleFunc("GET /panel/app.js", panel.Script)
	mux.HandleFunc("GET /panel/mobile.css", panel.MobileCSS)
	mux.HandleFunc("GET /panel/mobile.js", panel.MobileJS)
	mux.HandleFunc("GET /panel/favicon.svg", panel.Favicon)
	// 旧路径别名：只为兼容隧道里的习惯用法保留（公网入口层 404）。
	mux.HandleFunc("GET "+adminAlias, s.panelPage)
	mux.HandleFunc("GET "+adminAlias+"/{$}", s.panelPage)
}
