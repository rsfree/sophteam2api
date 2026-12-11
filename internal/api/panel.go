package api

import (
	_ "embed"
	"net/http"
)

//go:embed panel.html
var panelHTML []byte

// panel 只负责吐出静态页面，**刻意不做鉴权**：
//   - 页面本身是纯前端资源，不含任何密钥或业务数据；
//   - 前端靠 ensureKey() 弹窗索要 admin 密钥；页面若先返回 401，浏览器无法
//     在地址栏带 Bearer 头，弹窗永远执行不到 —— 密码正确也进不去 UI；
//   - 真正的门在 /admin/* 每个数据接口上（逐个 authorized()），泄露面为零；
//   - 到达这里的路径只有回环端口 127.0.0.1:39430 与 SSH 隧道，公网 /admin
//     已被 nginx 层 return 404 挡掉。
func (s *Server) panel(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(panelHTML)
}
