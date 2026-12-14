package sms

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHaozhumaFlow(t *testing.T) {
	var gotLogin, gotPhone, gotCode bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("token") == "" && q.Get("api") != "login" {
			t.Errorf("非登录接口缺 token: %s", r.URL.RawQuery)
		}
		switch q.Get("api") {
		case "login":
			gotLogin = true
			if q.Get("user") != "u1" || q.Get("pass") != "p1" {
				t.Errorf("login 参数不对: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"msg":"success","code":0,"token":"tok-fixed"}`))
		case "getSummary":
			_, _ = w.Write([]byte(`{"msg":"success","code":0,"money":"36.50","num":50}`))
		case "getPhone":
			if q.Get("token") != "tok-fixed" || q.Get("sid") != "1000" {
				t.Errorf("getPhone 参数不对: %s", r.URL.RawQuery)
			}
			if q.Get("phone") != "" {
				_, _ = w.Write([]byte(`{"code":"0","msg":"成功","phone":"` + q.Get("phone") + `","sid":"1000"}`))
				return
			}
			gotPhone = true
			_, _ = w.Write([]byte(`{"code":"0","msg":"成功","sid":"1000","phone":"19900001111","sp":"移动","phone_gsd":"广东"}`))
		case "getMessage":
			gotCode = true
			if q.Get("phone") != "19900001111" {
				t.Errorf("getMessage phone 不对: %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"code":"0","msg":"成功","sms":"【sophnet】您的验证码为 246810","yzm":"246810"}`))
		case "cancelRecv", "addBlacklist":
			_, _ = w.Write([]byte(`{"code":"0","data":"null","msg":"success"}`))
		default:
			t.Errorf("未预期接口: %s", q.Get("api"))
		}
	}))
	defer srv.Close()

	c := New(Config{Base: srv.URL, User: "u1", Pass: "p1", SID: "1000"})
	if !c.Configured() {
		t.Fatal("应视为已配置")
	}
	ctx := context.Background()
	sum, err := c.Summary(ctx)
	if err != nil || sum.Money != "36.50" || sum.Num != 50 {
		t.Fatalf("Summary: %+v err=%v", sum, err)
	}
	num, err := c.Rent(ctx, RentOptions{ISP: "1"})
	if err != nil || num.Phone != "19900001111" || num.SP != "移动" {
		t.Fatalf("Rent: %+v err=%v", num, err)
	}
	msg, err := c.Code(ctx, num.Phone, "")
	if err != nil || msg.Code != "246810" || !strings.Contains(msg.SMS, "sophnet") {
		t.Fatalf("Code: %+v err=%v", msg, err)
	}
	if err := c.Release(ctx, num.Phone, ""); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := c.Blacklist(ctx, num.Phone, ""); err != nil {
		t.Fatalf("Blacklist: %v", err)
	}
	if _, err := c.Assign(ctx, "19900001111", ""); err != nil {
		t.Fatalf("Assign: %v", err)
	}
	if !gotLogin || !gotPhone || !gotCode {
		t.Fatalf("接口未全部覆盖: login=%v phone=%v code=%v", gotLogin, gotPhone, gotCode)
	}
}

func TestHaozhumaNoCodeAndNotConfigured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api") == "login" {
			_, _ = w.Write([]byte(`{"code":0,"token":"t"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"0","msg":"成功","sms":"","yzm":""}`))
	}))
	defer srv.Close()
	c := New(Config{Base: srv.URL, User: "u", Pass: "p", SID: "1"})
	if _, err := c.Code(context.Background(), "19900001111", ""); !errors.Is(err, ErrNoCode) {
		t.Fatalf("空短信应返回 ErrNoCode，得到 %v", err)
	}

	// 失败响应 → APIError
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api") == "login" {
			_, _ = w.Write([]byte(`{"code":0,"token":"t"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":"-1","msg":"余额不足"}`))
	}))
	defer srv2.Close()
	c2 := New(Config{Base: srv2.URL, User: "u", Pass: "p", SID: "1"})
	_, err := c2.Rent(context.Background(), RentOptions{})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != -1 || !strings.Contains(ae.Msg, "余额不足") {
		t.Fatalf("应返回 APIError，得到 %v", err)
	}

	if New(Config{}).Configured() {
		t.Fatal("空配置不应视为已配置")
	}
}
