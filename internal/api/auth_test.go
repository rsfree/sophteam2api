package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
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
