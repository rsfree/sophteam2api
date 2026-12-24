package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// 调度策略接口：PATCH /panel/api/code/schedule 改 fill/rr + batch 并即时生效；
// GET /panel/api/code/accounts 带出 schedule；非法值 400、无 admin 401。
func TestCodeScheduleEndpoint(t *testing.T) {
	pool := codepool.New(t.TempDir(), sat.Config{}, &fakeSAT{tok: "sat-1", logged: true}, "p1")
	if _, err := pool.Add("acc2", &fakeSAT{tok: "sat-2", logged: true}); err != nil {
		t.Fatal(err)
	}
	s := &Server{AdminKey: "adm", CodePool: pool}
	mux := http.NewServeMux()
	s.registerCodeCredential(mux, "/panel/api")

	do := func(method, path, body, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 默认：fill / batch 1。
	rec := do(http.MethodGet, "/panel/api/code/accounts", "", "adm")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET accounts = %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Schedule struct {
			Mode  string `json:"mode"`
			Batch int    `json:"batch"`
		} `json:"schedule"`
		Accounts []struct {
			ID       string `json:"id"`
			InWindow bool   `json:"in_window"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Schedule.Mode != codepool.ScheduleFill || list.Schedule.Batch != 1 {
		t.Fatalf("默认调度 = %+v，期望 fill/1", list.Schedule)
	}
	inWin := 0
	for _, a := range list.Accounts {
		if a.InWindow {
			inWin++
		}
	}
	if inWin != 1 {
		t.Fatalf("batch=1 时 in_window 应恰有 1 个账号，实际 %d", inWin)
	}

	// 无 admin → 401；非法 mode → 400 且不改现状。
	if rec := do(http.MethodPatch, "/panel/api/code/schedule", `{"mode":"rr","batch":2}`, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 admin 应 401，得 %d", rec.Code)
	}
	if rec := do(http.MethodPatch, "/panel/api/code/schedule", `{"mode":"bogus"}`, "adm"); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 mode 应 400，得 %d %s", rec.Code, rec.Body.String())
	}
	if m, b := pool.Schedule(); m != codepool.ScheduleFill || b != 1 {
		t.Fatalf("非法请求后调度被改动: (%s,%d)", m, b)
	}

	// 合法更新：rr + batch 2 → 200，立即生效。
	rec = do(http.MethodPatch, "/panel/api/code/schedule", `{"mode":"rr","batch":2}`, "adm")
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH schedule = %d %s", rec.Code, rec.Body.String())
	}
	if m, b := pool.Schedule(); m != codepool.ScheduleRoundRobin || b != 2 {
		t.Fatalf("调度未生效: (%s,%d)", m, b)
	}
	if !strings.Contains(rec.Body.String(), `"mode":"rr"`) || !strings.Contains(rec.Body.String(), `"batch":2`) {
		t.Fatalf("响应缺 schedule: %s", rec.Body.String())
	}
	// 只改 batch（不传 mode）：mode 保留。
	rec = do(http.MethodPatch, "/panel/api/code/schedule", `{"batch":1}`, "adm")
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH batch = %d %s", rec.Code, rec.Body.String())
	}
	if m, b := pool.Schedule(); m != codepool.ScheduleRoundRobin || b != 1 {
		t.Fatalf("只改 batch 后 = (%s,%d)", m, b)
	}
	// 再 GET：schedule 与 in_window 跟随变化。
	rec = do(http.MethodGet, "/panel/api/code/accounts", "", "adm")
	if !strings.Contains(rec.Body.String(), `"schedule":{"batch":1,"mode":"rr"}`) {
		t.Fatalf("GET accounts 未带最新 schedule: %s", rec.Body.String())
	}
}
