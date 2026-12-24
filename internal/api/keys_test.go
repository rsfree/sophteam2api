package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
)

// 面板「API 密钥」（下游调用密钥）恢复后的契约：
//   - 管理面（/panel/api/keys*）只认 ADMIN_KEY：LOCAL_KEY 与面板新建的 sk-… 一律 401；
//   - 新建返回明文一次（sk- + 32 hex），列表只给尾号与使用计数；
//   - 启用的 sk-… 可调 /code/v1（Authorization: Bearer 或 x-api-key），禁用/删除立即失效；
//   - 面板新建的密钥不受 SOPHTEAM_CODE_ALLOW_LOCAL_KEY 影响（LOCAL_KEY 仍受该开关控制）。
func TestKeysCRUDAndCodeAccess(t *testing.T) {
	store := clientkeys.New("")
	s := &Server{AdminKey: "adm", LocalKey: "loc", Keys: store}
	keysMux := http.NewServeMux()
	s.registerKeys(keysMux, PanelAPI)
	chatMux := http.NewServeMux()
	RegisterChatCompat(chatMux, s)

	doKeys := func(method, path, token, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		keysMux.ServeHTTP(w, r)
		return w
	}

	// 管理面只认 ADMIN_KEY。
	if w := doKeys("GET", PanelAPI+"/keys", "loc", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("LOCAL_KEY 不应访问密钥管理面: %d", w.Code)
	}
	if w := doKeys("GET", PanelAPI+"/keys", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("无密钥不应访问密钥管理面: %d", w.Code)
	}
	if w := doKeys("GET", PanelAPI+"/keys", "adm", ""); w.Code != http.StatusOK {
		t.Fatalf("admin 列密钥: %d %s", w.Code, w.Body.String())
	}

	// 新建：明文只返回一次。
	w := doKeys("POST", PanelAPI+"/keys", "adm", `{"name":"cn","note":"客户端"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("新建密钥: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Token string `json:"token"`
		Key   struct {
			ID      string `json:"id"`
			Tail    string `json:"tail"`
			Enabled bool   `json:"enabled"`
		} `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析新建响应: %v", err)
	}
	if !strings.HasPrefix(created.Token, "sk-") || len(created.Token) != len("sk-")+32 {
		t.Fatalf("明文形态不对: %q", created.Token)
	}
	if !created.Key.Enabled || created.Key.Tail != created.Token[len(created.Token)-4:] {
		t.Fatalf("新建密钥元信息不对: %+v", created.Key)
	}
	token, id := created.Token, created.Key.ID

	// 列表不回明文，只给尾号与计数。
	w = doKeys("GET", PanelAPI+"/keys", "adm", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), token) {
		t.Fatalf("列表不应回明文: %d", w.Code)
	}
	var listed struct {
		Keys  []map[string]any `json:"keys"`
		Stats map[string]any   `json:"stats"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Keys) != 1 || listed.Keys[0]["tail"] != created.Key.Tail {
		t.Fatalf("列表内容不对: %+v", listed.Keys)
	}
	if listed.Stats["total"] != float64(1) || listed.Stats["enabled"] != float64(1) {
		t.Fatalf("stats 不对: %+v", listed.Stats)
	}

	// 面板新建的密钥不依赖 SOPHTEAM_CODE_ALLOW_LOCAL_KEY，直接可调 /code/v1。
	if s.CodeAllowLocalKey {
		t.Fatal("前置条件：本用例 CodeAllowLocalKey 应为 false")
	}
	postChat := func(hdrKey, hdrVal string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/code/v1/chat/completions", strings.NewReader(`{}`))
		r.Header.Set(hdrKey, hdrVal)
		w := httptest.NewRecorder()
		chatMux.ServeHTTP(w, r)
		return w
	}
	// 明文密钥通过鉴权（Code 未装配 → 503，说明已经过 401 关口）。
	if w := postChat("Authorization", "Bearer "+token); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Fatalf("面板 API 密钥应可调 /code/v1: %d %s", w.Code, w.Body.String())
	}
	if w := postChat("x-api-key", token); w.Code == http.StatusUnauthorized {
		t.Fatalf("x-api-key 也应接受 API 密钥: %d %s", w.Code, w.Body.String())
	}
	// 伪造密钥 401，且错误体是固定四键 invalid_api_key。
	w = postChat("Authorization", "Bearer sk-forged")
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), `"invalid_api_key"`) {
		t.Fatalf("伪造密钥应 401 invalid_api_key: %d %s", w.Code, w.Body.String())
	}
	// 默认口径下 LOCAL_KEY 不能调 /code/v1（仍受 SOPHTEAM_CODE_ALLOW_LOCAL_KEY 控制）。
	if w := postChat("Authorization", "Bearer loc"); w.Code != http.StatusUnauthorized {
		t.Fatalf("默认口径 LOCAL_KEY 仍应 401: %d", w.Code)
	}

	// 禁用 → 立即 401；启用 → 恢复。
	if w := doKeys("PATCH", PanelAPI+"/keys/"+id, "adm", `{"enabled":false}`); w.Code != http.StatusOK {
		t.Fatalf("禁用: %d %s", w.Code, w.Body.String())
	}
	if w := postChat("Authorization", "Bearer "+token); w.Code != http.StatusUnauthorized {
		t.Fatalf("禁用后应 401: %d", w.Code)
	}
	if w := doKeys("PATCH", PanelAPI+"/keys/"+id, "adm", `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("启用: %d %s", w.Code, w.Body.String())
	}
	if w := postChat("Authorization", "Bearer "+token); w.Code == http.StatusUnauthorized {
		t.Fatalf("启用后应恢复访问: %d", w.Code)
	}
	// 计数已累积（成功命中的 Verify 每次 +1）。
	w = doKeys("GET", PanelAPI+"/keys", "adm", "")
	var counted struct {
		Keys []struct {
			Requests int64 `json:"requests"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &counted); err != nil || len(counted.Keys) != 1 || counted.Keys[0].Requests < 3 {
		t.Fatalf("使用计数未累加: %s", w.Body.String())
	}

	// 客户端密钥不能改管理面。
	if w := doKeys("PATCH", PanelAPI+"/keys/"+id, token, `{"enabled":false}`); w.Code != http.StatusUnauthorized {
		t.Fatalf("客户端密钥不应能改密钥管理面: %d", w.Code)
	}
	if w := doKeys("DELETE", PanelAPI+"/keys/"+id, token, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("客户端密钥不应能删密钥管理面: %d", w.Code)
	}

	// 删除 → 立即失效；重复删除 404。
	if w := doKeys("DELETE", PanelAPI+"/keys/"+id, "adm", ""); w.Code != http.StatusOK {
		t.Fatalf("删除: %d %s", w.Code, w.Body.String())
	}
	if w := postChat("Authorization", "Bearer "+token); w.Code != http.StatusUnauthorized {
		t.Fatalf("删除后应 401: %d", w.Code)
	}
	if w := doKeys("DELETE", PanelAPI+"/keys/"+id, "adm", ""); w.Code != http.StatusNotFound {
		t.Fatalf("重复删除应 404: %d", w.Code)
	}
}

// Keys 未装配（nil）时管理接口 503，且不 panic；/code/v1 仍认 ADMIN_KEY。
func TestKeysStoreNil(t *testing.T) {
	s := &Server{AdminKey: "adm"}
	mux := http.NewServeMux()
	s.registerKeys(mux, PanelAPI)
	r := httptest.NewRequest(http.MethodGet, PanelAPI+"/keys", nil)
	r.Header.Set("Authorization", "Bearer adm")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("未装配 Keys 应 503: %d %s", w.Code, w.Body.String())
	}
	if !s.authorizedCode(authReq(t, "adm")) {
		t.Fatal("ADMIN_KEY 仍应可用")
	}
	if s.authorizedCode(authReq(t, "sk-anything")) {
		t.Fatal("未装配 Keys 时不应通过任何 sk-")
	}
}
