package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/sat"
)

func newCodeCredHarness(t *testing.T, handler http.HandlerFunc) (*Server, *http.ServeMux) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	s := &Server{
		AdminKey: "adm",
		Onboard:  onboard.NewClient(up.URL, up.Client()),
		SAT: sat.New(sat.Config{
			APIBase:   up.URL + "/api/open-apis/sophcode-cli",
			RelayBase: up.URL + "/api/open-apis",
			StatePath: t.TempDir() + "/sat.json",
			Client:    "sophcode-cli",
		}),
	}
	mux := http.NewServeMux()
	s.registerCodeCredential(mux, "/panel/api")
	return s, mux
}

func codeCredReq(mux *http.ServeMux, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/panel/api/code/credential", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer adm")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestCodeCredentialIssue(t *testing.T) {
	var approved bool
	_, mux := newCodeCredHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/open-apis/sophcode-cli/auth/device":
			_, _ = w.Write([]byte(`{"device_code":"dev-1","user_code":"ABCD-EFGH","expires_in":600,"interval":5}`))
		case "/api/open-apis/sophcode-cli/auth/device/authorization/approve":
			if r.Header.Get("Authorization") != "Bearer web-session-token" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"code":"SUDO_REQUIRED","message":"需要近期认证"}`))
				return
			}
			approved = true
			_, _ = w.Write([]byte(`{"status":0,"result":true}`))
		case "/api/open-apis/sophcode-cli/auth/device/token":
			_, _ = w.Write([]byte(`{"access_token":"sat-access-xyz","refresh_token":"sat-refresh-xyz","expires_in":3600}`))
		default:
			http.NotFound(w, r)
		}
	})

	rec := codeCredReq(mux, `{"access_token":"web-session-token"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK   bool `json:"ok"`
		Code struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
			ExpiresAt    string `json:"expires_at"`
			UserCode     string `json:"user_code"`
		} `json:"code"`
		Saved bool `json:"saved"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.OK || !approved || out.Code.AccessToken != "sat-access-xyz" || out.Code.RefreshToken != "sat-refresh-xyz" || out.Code.UserCode != "ABCD-EFGH" {
		t.Fatalf("凭证结果不对: %s", rec.Body.String())
	}
	if out.Saved {
		t.Fatal("save 未传时不应写入 SAT")
	}
}

func TestCodeCredentialNeedsRecentAuth(t *testing.T) {
	_, mux := newCodeCredHarness(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/open-apis/sophcode-cli/auth/device":
			_, _ = w.Write([]byte(`{"device_code":"dev-1","user_code":"ABCD-EFGH","expires_in":600,"interval":5}`))
		default:
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"SUDO_REQUIRED","message":"需要近期认证"}`))
		}
	})
	rec := codeCredReq(mux, `{"access_token":"stale-session"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，得到 %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "近期认证") {
		t.Fatalf("缺 hint: %s", rec.Body.String())
	}
}

func TestCodeCredentialRequiresAdmin(t *testing.T) {
	_, mux := newCodeCredHarness(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	req := httptest.NewRequest(http.MethodPost, "/panel/api/code/credential", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，得到 %d", rec.Code)
	}
}
