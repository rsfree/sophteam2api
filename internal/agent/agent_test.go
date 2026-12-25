package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTeam 模拟 sophteam.sophnet.com 的 Agent 会话接口（只实现池用到的端点）。
type fakeTeam struct {
	mu        sync.Mutex
	access    string
	refresh   string
	refreshes int
	models    []Model
	agents    map[string]*fakeAgent
	order     []string
	channel   map[string][]Message // chID → 消息（升序）
	runs      map[string]*fakeRun
	active    map[string]string // chID → 进行中的 run（同频道串行）
	runSeq    int
	msgSeq    int
	patches   int
}

type fakeAgent struct {
	id, name, chID string
	model          string
	version        int
}

type fakeRun struct {
	id, chID, reply, outMsg string
	status                  string
	polls                   int
}

func newFakeTeam(a ...*fakeAgent) *fakeTeam {
	f := &fakeTeam{
		access:  "access-1",
		refresh: "refresh-1",
		agents:  map[string]*fakeAgent{},
		channel: map[string][]Message{},
		runs:    map[string]*fakeRun{},
		active:  map[string]string{},
		models: []Model{
			{ID: "model-glm-5-3", DisplayName: "GLM-5.3", Label: "GLM-5.3", Kind: "named", Available: true, PriceFactor: 1.6},
			{ID: "model-qmodel-latest-63c08e9a", DisplayName: "Qwen4-Max-Preview", Label: "Qwen4-Max-Preview", Kind: "named", Available: true, PriceFactor: 1},
			{ID: "model-cmodel", DisplayName: "巅峰", Label: "巅峰", Kind: "named", Available: true, PriceFactor: 8},
		},
	}
	for _, ag := range a {
		f.agents[ag.id] = ag
		f.order = append(f.order, ag.id)
	}
	return f
}

func (f *fakeTeam) authed(r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return r.Header.Get("Authorization") == "Bearer "+f.access
}

func (f *fakeTeam) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sys/login/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RefreshToken string `json:"refreshToken"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		if body.RefreshToken == "" || body.RefreshToken != f.refresh {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":10025,"message":"invalid refresh"}`))
			return
		}
		f.refreshes++
		f.access = fmt.Sprintf("access-%d", f.refreshes+1)
		f.refresh = fmt.Sprintf("refresh-%d", f.refreshes+1)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": 0, "result": map[string]any{
			"token": f.access, "refreshToken": f.refresh,
			"expires": time.Now().Add(2 * time.Hour).Format(time.RFC3339Nano),
		}})
	})
	mux.HandleFunc("GET /api/digital-employee/models", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		f.mu.Lock()
		ms := append([]Model(nil), f.models...)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "available": true, "items": ms, "catalogue_scope": "cloud"})
	})
	mux.HandleFunc("GET /api/digital-employee/home/directory", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		f.mu.Lock()
		items := []map[string]any{{"member_kind": "human", "member_id": "62231", "display_name": "我"}}
		for _, id := range f.order {
			ag := f.agents[id]
			items = append(items, map[string]any{"member_kind": "agent", "member_id": ag.id, "display_name": ag.name})
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": items})
	})
	mux.HandleFunc("GET /api/digital-employee/agents/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		f.mu.Lock()
		ag := f.agents[r.PathValue("id")]
		f.mu.Unlock()
		if ag == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":"not_found","message":"Route not found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"agent": map[string]any{
				"agent_id": ag.id, "name": ag.name, "model": ag.model, "default_model": ag.model,
				"config_version": ag.version,
			},
			"channels": []map[string]any{
				{"ch_id": "ch-team", "name": "超级团队", "kind": "channel"},
				{"ch_id": ag.chID, "name": nil, "kind": "direct"},
			},
		})
	})
	mux.HandleFunc("PATCH /api/digital-employee/servers/{srv}/agents/{id}/profile", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		var body struct {
			DefaultModel string `json:"default_model"`
			Version      int    `json:"version"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		ag := f.agents[r.PathValue("id")]
		if ag == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":"not_found"}`))
			return
		}
		if body.Version != ag.version {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"status":"error","error":"version_conflict","message":"config changed"}`))
			return
		}
		ag.model = body.DefaultModel
		ag.version++
		f.patches++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "model": ag.model, "version": ag.version})
	})
	mux.HandleFunc("POST /api/digital-employee/messages/send", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		var body struct {
			ChID string `json:"ch_id"`
			Text string `json:"text"`
			Muid string `json:"muid"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		ch := body.ChID
		if f.active[ch] != "" {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"status":"error","error":"agent_busy","message":"still running"}`))
			return
		}
		ag := (*fakeAgent)(nil)
		for _, a := range f.agents {
			if a.chID == ch {
				ag = a
			}
		}
		if ag == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":"not_found"}`))
			return
		}
		f.msgSeq++
		userMsgID := fmt.Sprintf("msg-u-%d", f.msgSeq)
		f.channel[ch] = append(f.channel[ch], Message{MessageID: userMsgID, Text: body.Text, Sender: Member{MemberKind: "human", MemberID: "62231"}})
		f.runSeq++
		runID := fmt.Sprintf("run-%d", f.runSeq)
		f.runs[runID] = &fakeRun{id: runID, chID: ch, status: "queued", reply: "re:" + body.Text}
		f.active[ch] = runID
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok", "message_id": userMsgID, "ch_id": ch,
			"turn": map[string]any{"id": runID, "status": "queued"},
		})
	})
	mux.HandleFunc("GET /api/sophteam/v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		run := f.runs[r.PathValue("id")]
		if run == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","error":"not_found"}`))
			return
		}
		run.polls++
		switch {
		case run.polls == 1:
			run.status = "running"
		default:
			if run.status != "done" {
				run.status = "done"
				f.msgSeq++
				run.outMsg = fmt.Sprintf("msg-r-%d", f.msgSeq)
				f.channel[run.chID] = append(f.channel[run.chID], Message{MessageID: run.outMsg, Text: run.reply, Sender: Member{MemberKind: "agent", MemberID: "agt", DisplayName: "Agent"}})
				f.active[run.chID] = ""
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": run.status, "run_id": run.id,
			"output": map[string]any{"message_id": run.outMsg},
		})
	})
	mux.HandleFunc("GET /api/digital-employee/channels/{ch}/messages", func(w http.ResponseWriter, r *http.Request) {
		if !f.authed(r) {
			writeFakeUnauthorized(w)
			return
		}
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > 200 {
			limit = 50
		}
		f.mu.Lock()
		ms := f.channel[r.PathValue("ch")]
		f.mu.Unlock()
		if len(ms) > limit {
			ms = ms[len(ms)-limit:]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "items": ms})
	})
	return mux
}

func writeFakeUnauthorized(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"status":"error","error":"unauthorized","message":"Authentication required"}`))
}

func newTestPool(t *testing.T, f *fakeTeam) (*Pool, *httptest.Server) {
	t.Helper()
	ts := httptest.NewServer(f.handler())
	t.Cleanup(ts.Close)
	pool := NewPool(filepath.Join(t.TempDir(), "agent-accounts.json"), Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	pool.pollFirst = 2 * time.Millisecond
	pool.pollNext = 2 * time.Millisecond
	pool.pollReply = 2 * time.Millisecond
	return pool, ts
}

func TestAddAccountAndChat(t *testing.T) {
	f := newFakeTeam(
		&fakeAgent{id: "agt-glm", name: "GLM", chID: "ch-glm", model: "model-glm-5-3", version: 1},
		&fakeAgent{id: "agt-qwen", name: "Qwen", chID: "ch-qwen", model: "model-qmodel-latest-63c08e9a", version: 1},
	)
	pool, _ := newTestPool(t, f)
	ctx := context.Background()

	v, err := pool.AddAccount(ctx, "19261740496", "access-1", "refresh-1", time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if v.ID == "" || len(v.Agents) != 2 || !v.Enabled {
		t.Fatalf("账号视图异常: %+v", v)
	}
	if !pool.Enabled() {
		t.Fatal("池应可用")
	}
	// 目录里应含内置 + 实时的模型（实时覆盖内置）。
	ms := pool.Models(ctx)
	if len(ms) != 3 {
		t.Fatalf("模型目录应 3 个（实时），得到 %d", len(ms))
	}

	// 模型名解析：显示名 / 大小写 / 点号归一 / id / 中文标签。
	for _, name := range []string{"GLM-5.3", "glm-5.3", "glm-5-3", "model-glm-5-3", "  GLM-5.3 "} {
		m, err := pool.ResolveModel(ctx, name)
		if err != nil || m.ID != "model-glm-5-3" {
			t.Errorf("ResolveModel(%q) = %+v, %v", name, m, err)
		}
	}
	if m, err := pool.ResolveModel(ctx, "巅峰"); err != nil || m.ID != "model-cmodel" {
		t.Errorf("ResolveModel(巅峰) = %+v, %v", m, err)
	}
	if _, err := pool.ResolveModel(ctx, "gpt-4o"); !errors.Is(err, ErrModelNotFound) {
		t.Errorf("未知模型应 ErrModelNotFound，得到 %v", err)
	}

	// 模型已匹配的 Agent：不切模型、直接发消息。
	res, err := pool.Chat(ctx, "GLM-5.3", "你好")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Reply != "re:你好" || res.Model != "GLM-5.3" || res.ModelID != "model-glm-5-3" || res.AgentName != "GLM" || res.RunID == "" {
		t.Fatalf("Chat 结果异常: %+v", res)
	}
	if f.patches != 0 {
		t.Fatalf("模型已匹配不应切模型，patches=%d", f.patches)
	}

	// 没有任何 Agent 当前是「巅峰」：应自动切模型（PATCH），且只切一次。
	res2, err := pool.Chat(ctx, "巅峰", "第二问")
	if err != nil {
		t.Fatalf("Chat 巅峰: %v", err)
	}
	if f.patches != 1 {
		t.Fatalf("首次请求巅峰应切模型 1 次，patches=%d", f.patches)
	}
	if res2.ModelID != "model-cmodel" || res2.Reply != "re:第二问" {
		t.Fatalf("巅峰结果异常: %+v", res2)
	}
	// 再请求巅峰（同一 Agent 现在已是巅峰）→ 不再 PATCH。
	if _, err := pool.Chat(ctx, "巅峰", "第三问"); err != nil {
		t.Fatalf("Chat 巅峰 2: %v", err)
	}
	if f.patches != 1 {
		t.Fatalf("同一模型再次请求不应切模型，patches=%d", f.patches)
	}

	// 未知模型直接报错，不触达上游。
	if _, err := pool.Chat(ctx, "gpt-4o", "x"); !errors.Is(err, ErrModelNotFound) {
		t.Fatalf("未知模型应 ErrModelNotFound，得到 %v", err)
	}

	// 统计：1 个账号 2 个 Agent，请求 3 次成功。
	st := pool.Stats()
	if st["accounts"] != 1 || st["agents"] != 2 || st["requests"] != 3 || st["errors"] != 0 {
		t.Fatalf("Stats 异常: %v", st)
	}
}

func TestTokenRefreshAndRetry(t *testing.T) {
	f := newFakeTeam(&fakeAgent{id: "agt-1", name: "A", chID: "ch-1", model: "model-glm-5-3", version: 1})
	ts := httptest.NewServer(f.handler())
	defer ts.Close()
	path := filepath.Join(t.TempDir(), "agent-accounts.json")
	pool := NewPool(path, Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	pool.pollFirst, pool.pollNext, pool.pollReply = 2*time.Millisecond, 2*time.Millisecond, 2*time.Millisecond
	ctx := context.Background()

	// token 已过期：AddAccount 前会先刷新（refresh-1 → access-2/refresh-2）。
	if _, err := pool.AddAccount(ctx, "acct", "access-1", "refresh-1", time.Now().Add(-time.Minute)); err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if f.refreshes != 1 || f.access != "access-2" {
		t.Fatalf("过期 token 应刷新一次: refreshes=%d access=%s", f.refreshes, f.access)
	}
	// 刷新后的 token 必须立刻落盘（refreshToken 一次性轮换）。
	var doc stateDoc
	buf, _ := os.ReadFile(path)
	if err := json.Unmarshal(buf, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Accounts) != 1 || doc.Accounts[0].Token.Refresh != "refresh-2" || doc.Accounts[0].Token.Access != "access-2" {
		t.Fatalf("刷新后的 token 未落盘: %+v", doc.Accounts)
	}

	// 服务端把当前 access 作废（未到 exp）：一次 401 → 强制刷新 → 重试成功。
	f.mu.Lock()
	f.access = "server-invalidated"
	f.mu.Unlock()
	res, err := pool.Chat(ctx, "GLM-5.3", "hi")
	if err != nil {
		t.Fatalf("Chat after 401: %v", err)
	}
	if res.Reply != "re:hi" {
		t.Fatalf("reply=%q", res.Reply)
	}
	if f.refreshes != 2 {
		t.Fatalf("401 应触发一次强制刷新，refreshes=%d", f.refreshes)
	}
}

func TestPersistenceAndReload(t *testing.T) {
	f := newFakeTeam(
		&fakeAgent{id: "agt-1", name: "A", chID: "ch-1", model: "model-glm-5-3", version: 1},
		&fakeAgent{id: "agt-2", name: "B", chID: "ch-2", model: "model-qmodel-latest-63c08e9a", version: 3},
	)
	ts := httptest.NewServer(f.handler())
	defer ts.Close()
	path := filepath.Join(t.TempDir(), "agent-accounts.json")
	pool := NewPool(path, Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	pool.pollFirst, pool.pollNext, pool.pollReply = 2*time.Millisecond, 2*time.Millisecond, 2*time.Millisecond
	ctx := context.Background()
	av, err := pool.AddAccount(ctx, "main", "access-1", "refresh-1", time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	pool2 := NewPool(path, Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	pool2.pollFirst, pool2.pollNext, pool2.pollReply = 2*time.Millisecond, 2*time.Millisecond, 2*time.Millisecond
	if err := pool2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	list := pool2.List()
	if len(list) != 1 || list[0].ID != av.ID || list[0].Label != "main" || len(list[0].Agents) != 2 {
		t.Fatalf("重载后视图异常: %+v", list)
	}
	if list[0].Agents[1].Model != "model-qmodel-latest-63c08e9a" || list[0].Agents[1].Busy {
		t.Fatalf("重载后 Agent 状态异常: %+v", list[0].Agents[1])
	}
	if res, err := pool2.Chat(ctx, "Qwen4-Max-Preview", "reload"); err != nil || res.Reply != "re:reload" {
		t.Fatalf("重载后 Chat: %+v %v", res, err)
	}
	if !pool2.RemoveAccount(av.ID) || pool2.Enabled() {
		t.Fatal("删除账号后应不可用")
	}
	if _, err := pool2.Chat(ctx, "GLM-5.3", "x"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("空池应 ErrNoCapacity，得到 %v", err)
	}
}

func TestNoCapacityAndDisable(t *testing.T) {
	pool := NewPool("", Config{})
	ctx := context.Background()
	if _, err := pool.Chat(ctx, "GLM-5.3", "x"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("空池应 ErrNoCapacity，得到 %v", err)
	}
	// 无账号时模型目录用内置兜底（13 个，含中文显示名）。
	ms := pool.Models(ctx)
	if len(ms) != len(builtinModels) {
		t.Fatalf("内置目录应 %d 个，得到 %d", len(builtinModels), len(ms))
	}
	if m, err := pool.ResolveModel(ctx, "巅峰"); err != nil || m.ID != "model-cmodel" {
		t.Fatalf("内置目录解析失败: %+v %v", m, err)
	}

	f := newFakeTeam(&fakeAgent{id: "agt-1", name: "A", chID: "ch-1", model: "model-glm-5-3", version: 1})
	ts := httptest.NewServer(f.handler())
	defer ts.Close()
	p2 := NewPool("", Config{TeamBase: ts.URL, PlatformBase: ts.URL})
	p2.pollFirst, p2.pollNext, p2.pollReply = 2*time.Millisecond, 2*time.Millisecond, 2*time.Millisecond
	av, err := p2.AddAccount(ctx, "a", "access-1", "refresh-1", time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	p2.SetEnabled(av.ID, false)
	if _, err := p2.Chat(ctx, "GLM-5.3", "x"); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("禁用后应 ErrNoCapacity，得到 %v", err)
	}
}

func TestParallelChatsPickSeparateAgents(t *testing.T) {
	f := newFakeTeam(
		&fakeAgent{id: "agt-1", name: "A", chID: "ch-1", model: "model-glm-5-3", version: 1},
		&fakeAgent{id: "agt-2", name: "B", chID: "ch-2", model: "model-glm-5-3", version: 1},
	)
	pool, _ := newTestPool(t, f)
	ctx := context.Background()
	if _, err := pool.AddAccount(ctx, "a", "access-1", "refresh-1", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// fake 对同频道并发发送返回 409 agent_busy → 若池没把同一 Agent 串行化，这里会失败。
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := pool.Chat(ctx, "GLM-5.3", fmt.Sprintf("q%d", i))
			if err != nil {
				errs <- err
				return
			}
			if !strings.HasPrefix(res.Reply, "re:q") {
				errs <- fmt.Errorf("reply=%q", res.Reply)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发 Chat 失败: %v", err)
	}
	// 两个 Agent 都工作过（不会全压在一个 Agent 上）。
	view := pool.List()[0]
	if view.Requests != 4 || view.Agents[0].Requests+view.Agents[1].Requests != 4 {
		t.Fatalf("请求计数异常: %+v", view)
	}
	if view.Agents[0].Requests == 0 || view.Agents[1].Requests == 0 {
		t.Fatalf("并发应落到两个 Agent: %+v", view.Agents)
	}
}

func TestVersionConflictRetry(t *testing.T) {
	f := newFakeTeam(&fakeAgent{id: "agt-1", name: "A", chID: "ch-1", model: "model-glm-5-3", version: 1})
	pool, _ := newTestPool(t, f)
	ctx := context.Background()
	if _, err := pool.AddAccount(ctx, "a", "access-1", "refresh-1", time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// 别处把 Agent 的 version 改了：池里缓存的 version=1 过期 → PATCH 409 → 应重新取详情重试成功。
	f.mu.Lock()
	f.agents["agt-1"].model = "model-qmodel-latest-63c08e9a"
	f.agents["agt-1"].version = 5
	f.mu.Unlock()
	res, err := pool.Chat(ctx, "巅峰", "切模型")
	if err != nil {
		t.Fatalf("版本冲突后应重试成功: %v", err)
	}
	if res.Reply != "re:切模型" || res.ModelID != "model-cmodel" {
		t.Fatalf("结果异常: %+v", res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.agents["agt-1"].model != "model-cmodel" || f.agents["agt-1"].version != 6 {
		t.Fatalf("模型/版本未更新: %+v", f.agents["agt-1"])
	}
}
