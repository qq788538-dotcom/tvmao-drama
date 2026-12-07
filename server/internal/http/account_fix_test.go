package http

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// 7：云端连不上时发起登录返回带明确错误码的错误，不进入 pending。
func TestLoginStartCloudUnreachable(t *testing.T) {
	e := newAcctEnv(t)
	e.svc.SetProbe(func(context.Context) error { return errors.New("dial tcp 127.0.0.1:1: connection refused") })
	code, body, _ := e.do(t, "POST", "/api/v1/account/login/start", true)
	if code != 503 || !strings.Contains(body, `"code":"CLOUD_UNREACHABLE"`) || !strings.Contains(body, "连不上云端，请稍后再试") {
		t.Fatalf("login/start = %d %s", code, body)
	}
	if strings.Contains(body, "connection refused") || strings.Contains(body, "127.0.0.1") {
		t.Fatalf("响应不得回显网络错误原文：%s", body)
	}
	if v, _ := e.view(t); v.Status != "signedOut" {
		t.Fatalf("不得进入 pending：%+v", v)
	}
}

// 4：已登录时 GET 在等云端的 /me，期间退出；DELETE 返回 signedOut 之后，迟到的 GET 也必须回 signedOut。
func TestAccountLateGetAfterLogoutStaysSignedOut(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)
	inMe, release := make(chan struct{}), make(chan struct{})
	e.cloud.me = func() (*cloud.User, error) {
		close(inMe)
		<-release
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
	}
	late := make(chan acctView, 1)
	go func() { v, _ := e.view(t); late <- v }()
	<-inMe
	if code, body, _ := e.do(t, "DELETE", "/api/v1/account", true); code != 200 || !strings.Contains(body, `"status":"signedOut"`) {
		t.Fatalf("DELETE = %d %s", code, body)
	}
	close(release)
	if v := <-late; v.Status != "signedOut" || v.Email != "" || v.BalanceAvailable {
		t.Fatalf("迟到的 GET 应回 signedOut：%+v", v)
	}
}

// 2：未配置云端时接口一律是未登录的样子，即使库里还有旧会话。
func TestAccountUnconfiguredAfterLoginHidesIdentity(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)
	e.cloud.configured = false
	v, body := e.view(t)
	if v.Configured || v.Status != "signedOut" || v.Email != "" || strings.Contains(body, "userId") || strings.Contains(body, "expiresAt") {
		t.Fatalf("未配置时不得返回旧身份：%s", body)
	}
}
