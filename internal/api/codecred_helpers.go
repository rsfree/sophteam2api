package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rsfree/sophteam2api/internal/onboard"
)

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

// tailOf 返回字符串末尾 n 个字符（标签脱敏用）。
func tailOf(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}
