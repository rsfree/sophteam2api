package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rsfree/sophteam2api/internal/code"
)

func authReq(t *testing.T, token string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/code/v1/models", nil)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func TestAuthorizedCode(t *testing.T) {
	s := &Server{AdminKey: "adm", LocalKey: "loc"}
	if !s.authorizedCode(authReq(t, "adm")) {
		t.Fatal("ADMIN_KEY 应始终通过")
	}
	if s.authorizedCode(authReq(t, "loc")) {
		t.Fatal("默认口径不应接受 LOCAL_KEY")
	}
	s.CodeAllowLocalKey = true
	if !s.authorizedCode(authReq(t, "loc")) {
		t.Fatal("开关打开后应接受 LOCAL_KEY")
	}
	if !s.authorizedCode(authReq(t, "adm")) {
		t.Fatal("开关打开后 ADMIN_KEY 仍应通过")
	}
	if s.authorizedCode(authReq(t, "bad")) {
		t.Fatal("错误密钥不应通过")
	}

	// 未配置 LOCAL_KEY 时不能因为「空 == 空」放行
	s2 := &Server{AdminKey: "adm", CodeAllowLocalKey: true}
	if s2.authorizedCode(authReq(t, "")) || s2.authorizedCode(authReq(t, "anything")) {
		t.Fatal("LOCAL_KEY 为空时不应放行 code 通道")
	}
	// x-api-key 头等价
	r := httptest.NewRequest(http.MethodGet, "/code/v1/models", nil)
	r.Header.Set("x-api-key", "loc")
	if !s.authorizedCode(r) {
		t.Fatal("x-api-key 也应接受 LOCAL_KEY")
	}
}

func TestCodeNeverFallsBackToGenericAdmin(t *testing.T) {
	s := &Server{LocalKey: randToken(16), Code: code.New(code.Config{})}
	r := authReq(t, s.LocalKey)
	if !s.authorized(r) || s.authorizedCode(r) {
		t.Fatal("本地身份回落只能保留在通用管理入口")
	}
	s.CodeAllowLocalKey = true
	if !s.authorizedCode(r) {
		t.Fatal("显式启用后应允许推理")
	}
	mux := http.NewServeMux()
	s.registerCode(mux, PanelAPI)
	s.registerCodeCredential(mux, PanelAPI)
	for _, tc := range []struct{ method, path string }{{"POST", "run"}, {"GET", "models"}, {"GET", "status"}, {"GET", "accounts"}, {"POST", "credential"}} {
		req := httptest.NewRequest(tc.method, PanelAPI+"/code/"+tc.path, nil)
		req.Header.Set("x-api-key", s.LocalKey)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != 401 {
			t.Errorf("管理入口 %s 返回 %d", tc.path, w.Code)
		}
	}
	s.LocalKey = ""
	r = authReq(t, "")
	r.RemoteAddr = "127.0.0.1:80"
	if !s.authorized(r) || s.authorizedCode(r) || s.codeAdmin(r) {
		t.Fatal("Code 接口不能回落到回环地址")
	}
	s.AdminKey = randToken(16)
	if !s.codeAdmin(authReq(t, s.AdminKey)) {
		t.Fatal("管理身份应通过")
	}
}
