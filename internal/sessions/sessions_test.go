package sessions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fakeJWT(exp int64) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":` + itoa(exp) + `,"sub":"x"}`))
	return "eyJhbGciOiJIUzI1NiJ9." + payload + ".sig"
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestParseCredentialForms(t *testing.T) {
	cases := []struct {
		name        string
		text        string
		token, rf   string
		expectError bool
	}{
		{"localStorage JSON", `{"token":"abc.def.ghi","refreshToken":"rf-1"}`, "abc.def.ghi", "rf-1", false},
		{"snake_case JSON", `{"access_token":"a.b.c","refresh_token":"rf-2"}`, "a.b.c", "rf-2", false},
		{"k=v", `token=a.b.c; refreshToken=rf-3`, "a.b.c", "rf-3", false},
		{"cookie style", `access_token=a.b.c&refresh_token=rf-4`, "a.b.c", "rf-4", false},
		{"裸值", `a.b.c`, "a.b.c", "", false},
		{"JSON 缺 token", `{"refreshToken":"rf"}`, "", "", true},
		{"空串", `   `, "", "", true},
	}
	for _, c := range cases {
		got, err := ParseCredential(c.text)
		if c.expectError {
			if err == nil {
				t.Fatalf("%s: 期望报错，实际成功 %+v", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: 意外报错 %v", c.name, err)
		}
		if got.Token != c.token || got.Refresh != c.rf {
			t.Fatalf("%s: 得到 %+v，期望 token=%q refresh=%q", c.name, got, c.token, c.rf)
		}
	}
}

func TestImportIsIdempotentByFingerprint(t *testing.T) {
	st := New("")
	tok := fakeJWT(time.Now().Add(time.Hour).Unix())
	first, created, err := st.Import(`{"token":"`+tok+`","refreshToken":"r1"}`, "A")
	if err != nil || !created {
		t.Fatalf("首次导入应创建: created=%v err=%v", created, err)
	}
	second, created, err := st.Import(`{"token":"`+tok+`","refreshToken":"r2"}`, "")
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("同一 token 重复导入不应再次创建")
	}
	if second.ID != first.ID {
		t.Fatalf("指纹应一致：%s vs %s", second.ID, first.ID)
	}
	// refresh 以最新一次导入为准，note 不应被空值覆盖
	if _, rf, _ := st.Tokens(first.ID); rf != "r2" {
		t.Fatalf("refresh 未更新：%q", rf)
	}
	if second.Note != "A" {
		t.Fatalf("备注被空值覆盖：%q", second.Note)
	}
	if len(mustList(t, st)) != 1 {
		t.Fatal("重复导入产生了多余条目")
	}
}

func TestStorePersistsAndRestores(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.json")
	st := New(path)
	tok := fakeJWT(time.Now().Add(2 * time.Hour).Unix())
	item, _, err := st.Import(`{"token":"`+tok+`","refreshToken":"keep"}`, "主号")
	if err != nil {
		t.Fatal(err)
	}
	st.MarkProbes(map[string]ProbeResult{item.ID: {
		State: StateValid, UserID: "217041", DisplayName: "用户5314", OrgID: "srv_sophteam",
	}})
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("落盘权限应为 0600，实际 %o", mode)
	}

	re := New(path)
	if err := re.Load(); err != nil {
		t.Fatal(err)
	}
	got, ok := re.Get(item.ID)
	if !ok {
		t.Fatal("重启后会话丢失")
	}
	if got.UserID != "217041" || got.State != StateValid || got.Refresh != "keep" {
		t.Fatalf("恢复的元数据不对：%+v", got)
	}
	if views := mustList(t, re); len(views) != 1 || views[0].State != StateValid {
		t.Fatalf("视图状态未同步：%+v", views)
	}
}

func TestProbeClassifiesFourStates(t *testing.T) {
	var mode string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/user" {
			http.NotFound(w, r)
			return
		}
		switch mode {
		case "ok":
			_, _ = w.Write([]byte(`{"status":"ok","user_id":"217041","display_name":"用户5314","org_id":"srv_sophteam"}`))
		case "invalid":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":"error","error":"auth_required","message":"Authentication required"}`))
		case "blocked":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
		case "boom":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`gateway down`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())
	ctx := context.Background()
	tok := fakeJWT(time.Now().Add(time.Hour).Unix())

	mode = "ok"
	if r := c.Probe(ctx, tok); r.State != StateValid || r.UserID != "217041" {
		t.Fatalf("应判 valid，实际 %+v", r)
	}
	if r := c.Probe(ctx, tok); r.ExpiresAt.IsZero() {
		t.Fatal("valid 时应从 JWT 算出到期时间")
	}
	mode = "invalid"
	if r := c.Probe(ctx, tok); r.State != StateInvalid || r.Reason == "" {
		t.Fatalf("401 应判 invalid，实际 %+v", r)
	}
	mode = "blocked"
	if r := c.Probe(ctx, tok); r.State != StateBlocked {
		t.Fatalf("429 应判 blocked（不能当 invalid 摘号），实际 %+v", r)
	}
	mode = "boom"
	if r := c.Probe(ctx, tok); r.State != StateError {
		t.Fatalf("5xx 应判 error，实际 %+v", r)
	}
	mode = "weird"
	if r := c.Probe(ctx, tok); r.State != StateError {
		t.Fatalf("断言未命中应判 error，实际 %+v", r)
	}
}

func TestProbeNetworkFailureIsError(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", &http.Client{Timeout: 200 * time.Millisecond})
	if r := c.Probe(context.Background(), "x.y.z"); r.State != StateError {
		t.Fatalf("网络失败应为 error，实际 %+v", r)
	}
}

func TestRefreshRotatesTokens(t *testing.T) {
	newTok := fakeJWT(time.Now().Add(3 * time.Hour).Unix())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/sys/login/refresh" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["refreshToken"] != "old-refresh" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":10023,"message":"refresh token is not valid","error":{"code":"REFRESH_TOKEN_EXPIRED"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": 0, "message": "请求成功",
			"result": map[string]any{"token": newTok, "refreshToken": "new-refresh",
				"expires": time.Now().Add(3 * time.Hour).Format(time.RFC3339)},
		})
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())

	tok, rf, exp, err := c.Refresh(context.Background(), "old-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if tok != newTok || rf != "new-refresh" || exp.IsZero() {
		t.Fatalf("刷新结果不对：tok=%q rf=%q exp=%v", tok, rf, exp)
	}

	_, _, _, err = c.Refresh(context.Background(), "stale")
	var ae *APIError
	if err == nil || !asAPIError(err, &ae) || ae.Code != "REFRESH_TOKEN_EXPIRED" || ae.Status != 10023 {
		t.Fatalf("过期 refresh 应返回 APIError(code=REFRESH_TOKEN_EXPIRED, status=10023)，实际 %v", err)
	}
}

func TestRotateKeepsStoreConsistent(t *testing.T) {
	st := New("")
	old := fakeJWT(time.Now().Add(time.Minute).Unix())
	item, _, _ := st.Import(old, "B")
	newTok := fakeJWT(time.Now().Add(6 * time.Hour).Unix())
	st.Rotate(item.ID, newTok, "rf-new", time.Time{})
	got, _ := st.Get(item.ID)
	if got.Token != newTok || got.Refresh != "rf-new" || got.State != StateValid {
		t.Fatalf("轮换写回不完整：%+v", got)
	}
	if got.ExpiresAt.IsZero() || got.ExpiresAt.Before(time.Now()) {
		t.Fatalf("未按新 token 的 exp 更新到期时间：%v", got.ExpiresAt)
	}
}

func TestGrowthAndClaim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/sophteam/v1/growth/me":
			_, _ = w.Write([]byte(`{"status":"ok","invite_code":"0OZF0W","invite_url":"https://sophteam.sophnet.com/?invite=0OZF0W",
				"inviter_reward_yuan":30,"invitee_reward_yuan":30,"kol_invitee_reward_yuan":50,"welcome_reward_yuan":20,
				"new_user":true,"claim_until":1797081915013,"attribution":null,
				"invited":{"total":0,"rewarded":0,"pending_phone":0},"rewards_yuan_total":0,"records":[],
				"credit":{"status":"done","limit":100}}`))
		case "/api/sophteam/v1/growth/claim":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["code"] == "BADCOD" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":"error","error":{"code":"growth_code_not_found","message":"邀请码不存在"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","created":true,"attribution":{"kind":"invite","code":"` + body["code"] + `","status":"granted","grant_status":"granted","reward_yuan":30}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, srv.Client())

	g, err := c.Growth(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if g.InviteCode != "0OZF0W" || g.InviterRewardYuan != 30 || g.InviteeRewardYuan != 30 || !g.NewUser {
		t.Fatalf("增长档案解析不对：%+v", g)
	}
	if d := g.ClaimDeadline(); d.Year() != 2026 || d.Month() != time.December {
		t.Fatalf("claim_until 换算不对：%v", d)
	}

	raw, err := c.Claim(context.Background(), "t", "invite", "0OZF0W")
	if err != nil {
		t.Fatal(err)
	}
	out := ClaimStrings(raw)
	if out["status"] != "granted" || out["reward_yuan"] != "30" || out["created"] != "true" {
		t.Fatalf("领取结论解析不对：%+v", out)
	}

	_, err = c.Claim(context.Background(), "t", "invite", "BADCOD")
	var ae *APIError
	if err == nil || !asAPIError(err, &ae) || ae.Code != "growth_code_not_found" || ae.HTTPStatus != 404 {
		t.Fatalf("非法码应返回 growth_code_not_found，实际 %v", err)
	}
}

func TestJWTExpiryRejectsOpaqueToken(t *testing.T) {
	if _, ok := JWTExpiry("not-a-jwt"); ok {
		t.Fatal("非 JWT 不应解析出到期时间")
	}
	if _, ok := JWTExpiry("a.%%%.c"); ok {
		t.Fatal("非法 payload 不应解析成功")
	}
}

func mustList(t *testing.T, st *Store) []View {
	t.Helper()
	views, _ := st.List()
	return views
}

func asAPIError(err error, target **APIError) bool {
	ae, ok := err.(*APIError)
	if ok {
		*target = ae
	}
	return ok
}
