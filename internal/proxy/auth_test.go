package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
)

func TestAuthorizedWithClientKeys(t *testing.T) {
	store := clientkeys.New("")
	plain, _, err := store.Add("A", "")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{Keys: store} // LocalKey 为空，但有面板密钥 → 必须校验

	req := func(tok string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		return r
	}
	if !h.Authorized(req(plain)) {
		t.Fatal("面板密钥应通过")
	}
	if h.Authorized(req("sk-nope")) || h.Authorized(req("")) {
		t.Fatal("错误/空密钥不应通过")
	}

	// 没有面板密钥且 LOCAL_KEY 为空时保持旧行为（回环免校验）
	h2 := &Handler{}
	if !h2.Authorized(req("")) {
		t.Fatal("空配置应放行（兼容旧行为）")
	}
	// 有 LOCAL_KEY 时，面板密钥与 LOCAL_KEY 都可用
	h3 := &Handler{LocalKey: "sk-env", Keys: store}
	if !h3.Authorized(req("sk-env")) || !h3.Authorized(req(plain)) {
		t.Fatal("LOCAL_KEY 与面板密钥都应通过")
	}
}
