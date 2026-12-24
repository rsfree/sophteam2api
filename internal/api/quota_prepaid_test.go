package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rsfree/sophteam2api/internal/codepool"
	"github.com/rsfree/sophteam2api/internal/onboard"
	"github.com/rsfree/sophteam2api/internal/sat"
)

// 补额度（POST /panel/api/code/accounts/{id}/quota）要把「预付余额 = 充值余额 + 赠送余额
// （可用余额扣掉信控）」连同信控/欠费写进快照：租约准入只看预付，面板据此单独成列。
func TestCodeAccountQuotaRecordsPrepaid(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/orgs/joined-org":
			_, _ = w.Write([]byte(`{"status":0,"result":{"list":[{"id":300620,"name":"个人团队","orgType":"individual","isSpecificOrg":true}]}}`))
		case "/api/orgs/300620/token-plan/account":
			_, _ = w.Write([]byte(`{"status":0,"result":{"accountId":1,"planCode":"REWARD","quotaCredits":2400,"remainCredits":2400,"status":"ACTIVE"}}`))
		case "/api/orgs/300620/balance":
			_, _ = w.Write([]byte(`{"status":0,"result":{"currentBalance":129.48,"currentBalanceWithoutGift":0,"currentGiftBalance":29.48,"creditLimit":100.0,"currentDebt":0,"creditLimitScope":"SOPHTEAM"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	pool := codepool.New(t.TempDir(), sat.Config{}, &fakeSAT{tok: "sat-1", logged: true}, "p1")
	s := &Server{AdminKey: "adm", Onboard: onboard.NewClient(up.URL, up.Client()), CodePool: pool}
	mux := http.NewServeMux()
	s.registerCodeCredential(mux, "/panel/api")

	req := httptest.NewRequest(http.MethodPost, "/panel/api/code/accounts/primary/quota", strings.NewReader(`{"access_token":"web-sess"}`))
	req.Header.Set("Authorization", "Bearer adm")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	views := pool.List()
	if len(views) != 1 {
		t.Fatalf("视图数=%d", len(views))
	}
	v := views[0]
	if v.Prepaid == nil || *v.Prepaid != 29.48 {
		t.Fatalf("预付余额应为 29.48（充值 0 + 赠送 29.48，不含信控）: %+v", v.Prepaid)
	}
	if v.CreditLimit != 100 || v.Debt != 0 || v.Balance != 129.48 || v.Gift != 29.48 {
		t.Fatalf("余额拆分字段不对: %+v", v)
	}
	// 响应体（quota 对象）也要带出预付余额。
	if !strings.Contains(rec.Body.String(), `"prepaid":29.48`) {
		t.Fatalf("响应缺少 prepaid: %s", rec.Body.String())
	}
}
