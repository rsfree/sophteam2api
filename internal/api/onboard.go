package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/platform"
	"github.com/rsfree/sophteam2api/internal/sessions"
)

// registerOnboard 挂载一键接入。
//
// 边界：不代收验证码 —— 验证码由账号主人提供，本接口只做一次兑换。
func (s *Server) registerOnboard(mux *http.ServeMux, p string) {
	mux.HandleFunc("POST "+p+"/onboard", s.onboardAccount)
}

type onboardRequest struct {
	Phone         string `json:"phone"`
	Code          string `json:"code"`
	AccessToken   string `json:"access_token"`
	RefreshToken  string `json:"refresh_token"`
	OrgID         string `json:"org_id"`
	ProjectID     string `json:"project_id"`
	Label         string `json:"label"`
	KeyName       string `json:"key_name"`
	AddToPool     *bool  `json:"add_to_pool"`
	WithPlanKeys  *bool  `json:"with_plan_keys"`
	WithCode      *bool  `json:"with_code"`
	CreateOrg     *bool  `json:"create_org"`
	OrgName       string `json:"org_name"`
	OrgCode       string `json:"org_code"`
	CreateProject *bool  `json:"create_project"`
	ProjectName   string `json:"project_name"`
	SaveCode      bool   `json:"save_code"`
	SaveSession   bool   `json:"save_session"`
}

// onboardAccount 一次调用取齐：会话 → 组织 → 项目 → 明文密钥 → 余额/套餐。
//
// 分环节返回错误（stage = login/org/project/key），前端据此提示是「没组织」
// 还是「没项目」还是「无建 key 权限」，而不是笼统的 500。
func (s *Server) onboardAccount(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "admin 密钥不正确"})
		return
	}
	if s.Onboard == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "一键接入未启用"})
		return
	}
	var req onboardRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求体不是合法 JSON"})
		return
	}
	phone := strings.TrimSpace(req.Phone)
	code := strings.TrimSpace(req.Code)
	access := strings.TrimSpace(req.AccessToken)
	refresh := strings.TrimSpace(req.RefreshToken)
	if access == "" && refresh == "" && (phone == "" || code == "") {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "缺少凭据",
			"hint":  `传 {"phone":"…","code":"…"}，或 {"access_token":"…"} / {"refresh_token":"…"}`,
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")

	warnings := []string{}
	errs := map[string]string{}
	out := map[string]any{"ok": true}

	fail := func(stage string, err error) {
		status, code, msg, rid := onboardError(err)
		body := map[string]any{"ok": false, "stage": stage, "error": msg}
		if code != "" {
			body["code"] = code
		}
		if rid != "" {
			body["request_id"] = rid
		}
		if status != 0 {
			body["upstream"] = status
		}
		switch {
		case status == http.StatusUnauthorized && stage != "login":
			body["hint"] = "会话已失效：换一条新 token，或改用手机号 + 验证码"
		case status == http.StatusBadRequest && stage == "org":
			body["hint"] = "上游拒绝了建组织请求体：看 raw 里的 message（常见是 name/unifiedCode 规则或已被占用）"
		case status == http.StatusBadRequest && stage == "project":
			body["hint"] = "上游拒绝了建项目请求体：看 raw 里的 message（可能是路径/字段名不符）"
		}
		rawText := ""
		var ae *onboard.APIError
		if errors.As(err, &ae) && len(ae.Raw) > 0 {
			rawText = strings.TrimSpace(string(ae.Raw))
			if len(rawText) > 800 {
				rawText = rawText[:800] + "…"
			}
			body["raw"] = rawText
		}
		// 诊断信息落服务端日志（docker logs 可查），不含密钥
		log.Printf("[onboard] FAIL stage=%s upstream=%d code=%s rid=%s msg=%q raw=%q err=%v",
			stage, status, code, rid, msg, rawText, err)
		writeJSON(w, httpStatusFor(err), body)
	}

	// ① 会话
	var expires time.Time
	switch {
	case access != "":
		// 直接用调用方给的登录态
	case refresh != "":
		// 用 refresh 续期：一次性轮换，续完只能由本流程（或会话池）持有
		if s.Welfare != nil {
			if _, wrefresh, _ := s.Welfare.Client().Tokens(); wrefresh != "" && wrefresh == refresh {
				writeJSON(w, http.StatusConflict, map[string]string{
					"error": "该 refresh token 由福利中心持有，不能在这里续期",
					"hint":  "refresh 一次性轮换，两处续期会互相作废；请改用 access_token 或手机号验证码",
				})
				return
			}
		}
		sess, err := s.Onboard.Refresh(ctx, refresh)
		if err != nil {
			fail("login", err)
			return
		}
		access = sess.AccessToken
		refresh = sess.RefreshToken
		expires = sess.Expires
	default:
		sess, err := s.Onboard.Login(ctx, phone, code)
		if err != nil {
			fail("login", err)
			return
		}
		access = sess.AccessToken
		refresh = sess.RefreshToken
		expires = sess.Expires
	}
	if expires.IsZero() {
		if t, ok := sessions.JWTExpiry(access); ok {
			expires = t
		}
	}
	out["session"] = map[string]any{
		"access_tail": tailOf(access, 4),
		"has_refresh": refresh != "",
		"expires_at":  rfc3339OrEmpty(expires),
	}

	// 账号档案：失败不阻断（部分账号没有这个端点）
	if me, err := s.Onboard.Me(ctx, access); err != nil {
		errs["user"] = err.Error()
	} else {
		out["user"] = me
	}

	// ② 组织：全新账号（验证码登录即注册）没有任何组织时，按「注册」补齐
	orgs, err := s.Onboard.Orgs(ctx, access)
	if err != nil {
		fail("org", err)
		return
	}
	if len(orgs) == 0 && (req.CreateOrg == nil || *req.CreateOrg) {
		name := strings.TrimSpace(req.OrgName)
		if name == "" {
			name = "sophteam-" + tailOf(phone, 4)
		}
		code := strings.TrimSpace(req.OrgCode)
		if code == "" {
			code = phone
		}
		created, cerr := s.Onboard.CreateOrg(ctx, access, name, code, "")
		if cerr != nil {
			fail("org", fmt.Errorf("账号下没有组织，自动创建也失败: %w", cerr))
			return
		}
		out["org_created"] = true
		orgs = []onboard.Org{*created}
	}
	org, err := pickOrg(orgs, strings.TrimSpace(req.OrgID))
	if err != nil {
		fail("org", err)
		return
	}
	out["org"] = org

	// ③ 项目：组织下没有项目时自动建（新组织常见）
	projects, err := s.Onboard.Projects(ctx, access, org.ID)
	if err != nil {
		fail("project", err)
		return
	}
	if len(projects) == 0 && (req.CreateProject == nil || *req.CreateProject) {
		name := strings.TrimSpace(req.ProjectName)
		if name == "" {
			name = "sophteam-project"
		}
		created, perr := s.Onboard.CreateProject(ctx, access, org.ID, name)
		if perr != nil {
			fail("project", fmt.Errorf("组织下没有项目，自动创建也失败: %w", perr))
			return
		}
		out["project_created"] = true
		projects = []onboard.Project{*created}
	}
	proj, err := pickProject(projects, strings.TrimSpace(req.ProjectID))
	if err != nil {
		fail("project", err)
		return
	}
	out["project"] = proj

	// ④ 明文密钥（全链路唯一不需要二次验证的出口）
	keyName := strings.TrimSpace(req.KeyName)
	if keyName == "" {
		keyName = "sophteam2api"
	}
	key, err := s.Onboard.CreateKey(ctx, access, proj.ID, keyName)
	if err != nil {
		fail("key", err)
		return
	}
	out["key"] = key

	// ⑤ 用新密钥探一次目录：<=2 说明这把 key 还没覆盖任何服务
	if n, err := s.Onboard.ModelsCount(ctx, s.Upstream, key.APIKey); err != nil {
		errs["verify"] = err.Error()
	} else {
		out["models_count"] = n
		if n <= 2 {
			warnings = append(warnings,
				"新密钥目前只看到 2 个公开模型：项目里还没有添加服务，调用会失败。先在控制台给项目添加模型后再试。")
		}
	}

	// ⑥ 余额 / 套餐：借道 platform.Client，只读且失败不阻断
	pc := &platform.Client{OrgID: org.ID, Fetch: func(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
		return s.Onboard.Get(ctx, access, path, q)
	}}
	if bal, err := pc.Balance(ctx); err != nil {
		errs["balance"] = err.Error()
	} else {
		out["balance"] = bal
		if bal.CurrentBalance <= 0 {
			warnings = append(warnings,
				"组织余额为 0（或欠费）：按量密钥调用会返回 402，需先充值或使用赠送金。")
		}
	}
	if acc, err := pc.PlanAccount(ctx); err != nil {
		errs["plan"] = err.Error()
	} else {
		out["plan"] = acc
	}
	addToPool := req.AddToPool == nil || *req.AddToPool
	baseLabel := strings.TrimSpace(req.Label)
	if baseLabel == "" {
		baseLabel = strings.TrimSpace(proj.Name)
	}
	if baseLabel == "" {
		baseLabel = strings.TrimSpace(org.Name)
	}
	if baseLabel == "" {
		baseLabel = "onboard-" + tailOf(key.APIKey, 4)
	}

	// ⑥.5 套餐密钥（stkp-）：列出 → 逐个 reveal 取明文。
	// 实测刚登录后的「近期认证」窗口内 reveal 直接 200 返回明文；窗口外才是
	// 403 SUDO_REQUIRED。此时只告警，不影响按量密钥与入池。
	if req.WithPlanKeys == nil || *req.WithPlanKeys {
		keys, err := s.Onboard.PlanKeys(ctx, access, org.ID)
		if err != nil {
			errs["plan_keys"] = err.Error()
		} else {
			for i := range keys {
				if keys[i].Revealed {
					if addToPool && s.Pool != nil {
						a, perr := s.Pool.Add(keys[i].APIKey, baseLabel+"-stkp", nil, nil, nil)
						if perr != nil {
							keys[i].Error = perr.Error()
						} else {
							keys[i].AccountID = a.ID
						}
					}
				} else {
					warnings = append(warnings,
						"stkp 明文未取到（id "+keys[i].ID+"）：会话可能不在近期认证窗口，重新登录后再试")
				}
			}
			if addToPool && s.Pool != nil {
				_ = s.Pool.Save(false)
			}
			out["plan_keys"] = keys
		}
	}

	// ⑦ 入池（默认开）。重复的密钥由 Pool.Add 幂等更新。
	if addToPool && s.Pool != nil {
		a, err := s.Pool.Add(key.APIKey, baseLabel, nil, nil, nil)
		if err != nil {
			errs["pool"] = err.Error()
		} else {
			_ = s.Pool.Save(false)
			out["account"] = a.View(time.Now())
		}
	}

	// ⑦.5 code 凭证（SophCode 设备授权）：用刚登录的 Web 会话替本人确认设备码，
	// 换取 access/refresh（/code 通道用，消耗 SOPHTEAM_CODE 额度）。
	// 与 /v1 的 key 是两套凭证，互不通用。
	if req.WithCode == nil || *req.WithCode {
		if cred, err := s.bootstrapCodeCredential(ctx, access); err != nil {
			warnings = append(warnings, "code 凭证未取到："+err.Error())
		} else {
			saved := false
			if req.SaveCode && s.SAT != nil {
				if err := s.SAT.ImportDeviceTokens(cred.AccessToken, cred.RefreshToken, cred.ExpiresAt); err != nil {
					errs["code_save"] = err.Error()
				} else {
					saved = true
				}
			}
			out["code"] = map[string]any{
				"access_token":  cred.AccessToken,
				"refresh_token": cred.RefreshToken,
				"expires_at":    rfc3339OrEmpty(cred.ExpiresAt),
				"user_code":     cred.UserCode,
				"saved":         saved,
			}
		}
	}

	// ⑧ 可选：把会话导入会话池（refresh token 必须独占，故只在一处持有）
	if req.SaveSession && refresh != "" && s.Sessions != nil {
		if s.Welfare != nil {
			if wtoken, _, _ := s.Welfare.Client().Tokens(); wtoken != "" && wtoken == access {
				warnings = append(warnings, "该会话由福利中心持有，未重复导入（refresh 一次性轮换会互相作废）。")
			} else {
				s.saveOnboardSession(access, refresh, errs, &warnings)
			}
		} else {
			s.saveOnboardSession(access, refresh, errs, &warnings)
		}
	}

	if len(errs) > 0 {
		out["errors"] = errs
	}
	out["warnings"] = warnings
	orgID, projID := "", ""
	if o, ok := out["org"].(onboard.Org); ok {
		orgID = o.ID
	}
	if pj, ok := out["project"].(onboard.Project); ok {
		projID = pj.ID
	}
	log.Printf("[onboard] OK org=%s project=%s org_created=%v project_created=%v models=%v warnings=%d errors=%d",
		orgID, projID, out["org_created"] == true, out["project_created"] == true, out["models_count"], len(warnings), len(errs))
	writeJSON(w, http.StatusOK, out)
}

// bootstrapCodeCredential 设备授权一步到位：申请设备码 → 用 Web 会话确认 → 兑换凭证。
func (s *Server) bootstrapCodeCredential(ctx context.Context, sessionToken string) (*onboard.CodeCredential, error) {
	dev, err := s.Onboard.CodeDeviceStart(ctx)
	if err != nil {
		return nil, fmt.Errorf("申请设备码: %w", err)
	}
	if err := s.Onboard.CodeApprove(ctx, sessionToken, dev.UserCode); err != nil {
		return nil, fmt.Errorf("确认设备授权: %w", err)
	}
	cred, err := s.Onboard.CodeExchange(ctx, dev.DeviceCode)
	if err != nil {
		return nil, fmt.Errorf("兑换设备凭证: %w", err)
	}
	cred.UserCode = dev.UserCode
	return cred, nil
}

func (s *Server) saveOnboardSession(access, refresh string, errs map[string]string, warnings *[]string) {
	blob, _ := json.Marshal(map[string]string{"token": access, "refreshToken": refresh})
	_, created, err := s.Sessions.Import(string(blob), "onboard")
	if err != nil {
		errs["session"] = err.Error()
		return
	}
	if !created {
		*warnings = append(*warnings, "该会话已在会话池中，未重复导入。")
		return
	}
	_ = s.Sessions.Save()
}

func pickOrg(orgs []onboard.Org, want string) (onboard.Org, error) {
	if len(orgs) == 0 {
		return onboard.Org{}, &onboard.APIError{
			HTTPStatus: http.StatusConflict, Code: "no_org",
			Message: "该账号没有可用组织：先在控制台创建组织/项目，再回来接入",
		}
	}
	if want != "" {
		for _, o := range orgs {
			if o.ID == want {
				return o, nil
			}
		}
		return onboard.Org{}, &onboard.APIError{
			HTTPStatus: http.StatusNotFound, Code: "org_not_found",
			Message: "指定的 org_id 不属于该账号",
		}
	}
	if len(orgs) > 1 {
		// 实测新账号会同时挂在「个人团队（orgType=individual）」与旧的测试组织下，
		// 默认取个人团队；只有真的分不清时才要求调用方显式传 org_id。
		personal := make([]onboard.Org, 0, len(orgs))
		for _, o := range orgs {
			if o.Type == "individual" || o.Specific {
				personal = append(personal, o)
			}
		}
		if len(personal) == 1 {
			return personal[0], nil
		}
		ids := make([]string, 0, len(orgs))
		for _, o := range orgs {
			ids = append(ids, o.ID)
		}
		return onboard.Org{}, &onboard.APIError{
			HTTPStatus: http.StatusConflict, Code: "org_ambiguous",
			Message: "该账号属于多个组织，请显式传 org_id（候选：" + strings.Join(ids, ", ") + "）",
		}
	}
	return orgs[0], nil
}

func pickProject(projects []onboard.Project, want string) (onboard.Project, error) {
	if len(projects) == 0 {
		return onboard.Project{}, &onboard.APIError{
			HTTPStatus: http.StatusConflict, Code: "no_project",
			Message: "该组织下没有项目：控制台建项目并添加服务后再接入",
		}
	}
	if want != "" {
		for _, p := range projects {
			if p.ID == want {
				return p, nil
			}
		}
		return onboard.Project{}, &onboard.APIError{
			HTTPStatus: http.StatusNotFound, Code: "project_not_found",
			Message: "指定的 project_id 不在该组织下",
		}
	}
	if len(projects) > 1 {
		ids := make([]string, 0, len(projects))
		for _, p := range projects {
			ids = append(ids, p.ID)
		}
		return onboard.Project{}, &onboard.APIError{
			HTTPStatus: http.StatusConflict, Code: "project_ambiguous",
			Message: "组织下有多个项目，请显式传 project_id（候选：" + strings.Join(ids, ", ") + "）",
		}
	}
	return projects[0], nil
}

// onboardError 拆出上游状态 / 业务码 / 文案 / request_id。
func onboardError(err error) (int, string, string, string) {
	var ae *onboard.APIError
	if errors.As(err, &ae) {
		return ae.HTTPStatus, ae.Code, ae.Message, ae.RequestID
	}
	return 0, "", err.Error(), ""
}

// httpStatusFor 把上游语义映射成面板语义。
func httpStatusFor(err error) int {
	var ae *onboard.APIError
	if !errors.As(err, &ae) {
		return http.StatusBadGateway
	}
	switch ae.HTTPStatus {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests:
		return ae.HTTPStatus
	}
	return http.StatusBadGateway
}

func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}
