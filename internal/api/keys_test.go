package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/clientkeys"
)

func newKeysHarness(t *testing.T) (*Server, *http.ServeMux) {
	t.Helper()
	s := &Server{AdminKey: "adm", Keys: clientkeys.New("")}
	mux := http.NewServeMux()
	s.registerKeys(mux, "/panel/api")
	return s, mux
}

func keysReq(mux *http.ServeMux, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer adm")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestClientKeysCRUD(t *testing.T) {
	_, mux := newKeysHarness(t)

	rec := keysReq(mux, http.MethodPost, "/panel/api/keys", `{"name":"合作方A","note":"读"} `)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		OK    bool           `json:"ok"`
		Token string         `json:"token"`
		Key   clientkeys.Key `json:"key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.Token, "sk-") || created.Key.ID == "" || created.Key.Tail == "" {
		t.Fatalf("创建返回不对: %+v", created)
	}
	if strings.Contains(rec.Body.String(), created.Key.Hash) {
		// 哈希本身可以出现在列表里，但不能把明文混进去；这里只做一次存在性提示
	}

	rec = keysReq(mux, http.MethodGet, "/panel/api/keys", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "合作方A") {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), created.Token) {
		t.Fatal("列表不应返回明文")
	}

	rec = keysReq(mux, http.MethodPatch, "/panel/api/keys/"+created.Key.ID, `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	if rec = keysReq(mux, http.MethodDelete, "/panel/api/keys/"+created.Key.ID, ""); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if rec = keysReq(mux, http.MethodDelete, "/panel/api/keys/"+created.Key.ID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("二次删除应 404: %d", rec.Code)
	}
}

func TestClientKeysRequireAdmin(t *testing.T) {
	_, mux := newKeysHarness(t)
	req := httptest.NewRequest(http.MethodGet, "/panel/api/keys", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("非 admin 应 401，得到 %d", rec.Code)
	}
}
