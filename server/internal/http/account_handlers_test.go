package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/account"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/db/dbtest"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/localauth"
)

const (
	acctSecretToken = "desk_ACCT_SECRET_TOKEN_0123456789"
	acctSecretCode  = "auth-code-SECRET-0123456789"
)

type acctStubCloud struct {
	configured bool
	exchange   func(cloud.ExchangeRequest) (*cloud.Session, error)
	me         func() (*cloud.User, error)
	exchanges  atomic.Int32
}

func (c *acctStubCloud) Configured() bool { return c.configured }
func (c *acctStubCloud) LoginURL(redirectURI, state, challenge string) (string, error) {
	if !c.configured {
		return "", cloud.ErrNotConfigured
	}
	real, _ := cloud.NewClient(cloud.Options{Origin: "http://cloud.test"})
	return real.LoginURL(redirectURI, state, challenge)
}
func (c *acctStubCloud) Exchange(_ context.Context, r cloud.ExchangeRequest) (*cloud.Session, error) {
	c.exchanges.Add(1)
	return c.exchange(r)
}
func (c *acctStubCloud) Me(context.Context) (*cloud.User, error) { return c.me() }

type acctEnv struct {
	srv   *httptest.Server
	cloud *acctStubCloud
	svc   *account.Service
	host  string
}

func newAcctEnv(t *testing.T) *acctEnv {
	t.Helper()
	stub := &acctStubCloud{
		configured: true,
		exchange: func(r cloud.ExchangeRequest) (*cloud.Session, error) {
			return &cloud.Session{AccessToken: acctSecretToken, ExpiresAt: time.Now().Add(time.Hour), State: r.State,
				User: cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}}, nil
		},
		me: func() (*cloud.User, error) {
			return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
		},
	}
	svc := account.New(account.NewSQLStore(dbtest.Open(t)), 5123, nil)
	svc.SetCloud(stub)
	svc.SetOrigin("http://cloud.test")
	env := &acctEnv{cloud: stub, svc: svc}
	var hosts []string
	env.srv = httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		NewRouter(Deps{
			Auth:    localauth.Config{Token: testToken, AllowedOrigins: []string{"tauri://localhost"}, AllowedHosts: hosts},
			DataDir: t.TempDir(),
			Version: "test",
			Account: NewAccountHandler(svc, hosts),
		}).ServeHTTP(w, r)
	}))
	t.Cleanup(env.srv.Close)
	env.host = strings.TrimPrefix(env.srv.URL, "http://")
	hosts = []string{env.host}
	return env
}

// do 发请求；withToken 为 true 时带本地令牌。
func (e *acctEnv) do(t *testing.T, method, path string, withToken bool) (int, string, nethttp.Header) {
	t.Helper()
	req, _ := nethttp.NewRequest(method, e.srv.URL+path, nil)
	if withToken {
		req.Header.Set("Authorization", "Bearer "+testToken)
	}
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (e *acctEnv) startLogin(t *testing.T) (state string) {
	t.Helper()
	code, body, _ := e.do(t, "POST", "/api/v1/account/login/start", true)
	if code != 200 {
		t.Fatalf("login/start = %d %s", code, body)
	}
	var out struct {
		LoginURL  string `json:"loginUrl"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(out.LoginURL)
	if err != nil {
		t.Fatal(err)
	}
	if out.ExpiresAt == "" {
		t.Fatal("缺 expiresAt")
	}
	return u.Query().Get("state")
}

func (e *acctEnv) callback(t *testing.T, query string) (int, string, nethttp.Header) {
	return e.do(t, "GET", "/api/v1/account/login/callback?"+query, false)
}

type acctView struct {
	Configured       bool   `json:"configured"`
	Status           string `json:"status"`
	Email            string `json:"email"`
	BalanceCredits   *int64 `json:"balanceCredits"`
	BalanceAvailable bool   `json:"balanceAvailable"`
	Notice           string `json:"notice"`
}

func (e *acctEnv) view(t *testing.T) (acctView, string) {
	t.Helper()
	code, body, _ := e.do(t, "GET", "/api/v1/account", true)
	if code != 200 {
		t.Fatalf("GET /account = %d %s", code, body)
	}
	var v acctView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v, body
}

func (e *acctEnv) login(t *testing.T) {
	t.Helper()
	state := e.startLogin(t)
	if code, body, _ := e.callback(t, "code="+acctSecretCode+"&state="+state); code != 200 {
		t.Fatalf("callback = %d %s", code, body)
	}
}

func TestAccountRoutesNeedLocalToken(t *testing.T) {
	e := newAcctEnv(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/account"}, {"DELETE", "/api/v1/account"}, {"POST", "/api/v1/account/login/start"},
		// 回调路由只放行 GET；别的方法仍要本地令牌
		{"POST", "/api/v1/account/login/callback?code=c&state=s"},
		{"HEAD", "/api/v1/account/login/callback?code=c&state=s"},
		{"GET", "/api/v1/account/login/callback/"},
		{"GET", "/api/v1/account/login/callbackx"},
	} {
		if code, _, _ := e.do(t, c.method, c.path, false); code != 401 {
			t.Errorf("%s %s 无令牌 = %d，want 401", c.method, c.path, code)
		}
	}
}

func TestAccountNotConfigured(t *testing.T) {
	e := newAcctEnv(t)
	e.cloud.configured = false
	v, _ := e.view(t)
	if v.Configured || v.Status != "signedOut" {
		t.Fatalf("view = %+v", v)
	}
	code, body, _ := e.do(t, "POST", "/api/v1/account/login/start", true)
	if code != 409 || !strings.Contains(body, "CLOUD_NOT_CONFIGURED") || !strings.Contains(body, "未配置云端") {
		t.Fatalf("login/start = %d %s", code, body)
	}
}

// 回调：不带 state、带错的 state、带对的 state。
func TestCallbackStates(t *testing.T) {
	e := newAcctEnv(t)
	state := e.startLogin(t)

	for name, q := range map[string]string{
		"不带 state":  "code=" + acctSecretCode,
		"空 state":   "code=" + acctSecretCode + "&state=",
		"不带 code":   "state=" + state,
		"什么都不带":     "",
		"编造的 state": "code=" + acctSecretCode + "&state=forged-state-1234567890",
	} {
		code, body, _ := e.callback(t, q)
		if code != 400 {
			t.Errorf("%s: code = %d, want 400", name, code)
		}
		if strings.Contains(body, acctSecretCode) || strings.Contains(body, "forged-state") || strings.Contains(body, state) {
			t.Errorf("%s: 页面回显了请求内容：%s", name, body)
		}
	}
	if e.cloud.exchanges.Load() != 0 {
		t.Fatal("没有对的 state 就不得去换令牌")
	}
	if v, _ := e.view(t); v.Status != "pending" {
		t.Fatalf("失败的回调不得动进行中的登录：%+v", v)
	}

	code, body, hdr := e.callback(t, "code="+acctSecretCode+"&state="+state)
	if code != 200 || !strings.Contains(body, "可以回到喵剧了") {
		t.Fatalf("对的 state = %d %s", code, body)
	}
	if strings.Contains(body, acctSecretToken) || strings.Contains(body, acctSecretCode) {
		t.Fatalf("成功页里有令牌或授权码：%s", body)
	}
	if hdr.Get("Cache-Control") != "no-store" || hdr.Get("Referrer-Policy") != "no-referrer" || hdr.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("响应头不对：%v", hdr)
	}

	// 重放同一个回调：被拒，不再换令牌，登录保持
	code, body, _ = e.callback(t, "code="+acctSecretCode+"&state="+state)
	if code != 400 || strings.Contains(body, "可以回到喵剧了") {
		t.Fatalf("重放 = %d %s", code, body)
	}
	if e.cloud.exchanges.Load() != 1 {
		t.Fatalf("exchanges = %d", e.cloud.exchanges.Load())
	}
	if v, _ := e.view(t); v.Status != "signedIn" {
		t.Fatalf("重放不得把人踢下线：%+v", v)
	}
}

func TestCallbackExchangeFailureShowsReasonWithoutSecrets(t *testing.T) {
	e := newAcctEnv(t)
	e.cloud.exchange = func(cloud.ExchangeRequest) (*cloud.Session, error) {
		return nil, &cloud.APIError{Status: 400, Code: cloud.CodeCodeInvalid, Message: "code " + acctSecretCode + " 无效"}
	}
	state := e.startLogin(t)
	code, body, _ := e.callback(t, "code="+acctSecretCode+"&state="+state)
	if code != 400 || !strings.Contains(body, "授权码无效") {
		t.Fatalf("callback = %d %s", code, body)
	}
	if strings.Contains(body, acctSecretCode) {
		t.Fatalf("页面回显了授权码：%s", body)
	}
	v, _ := e.view(t)
	if v.Status != "signedOut" || !strings.Contains(v.Notice, "授权码无效") {
		t.Fatalf("view = %+v", v)
	}
}

func TestCallbackStrangerWhileSignedInKeepsLogin(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)
	code, _, _ := e.callback(t, "code=evil&state=forged")
	if code != 400 {
		t.Fatalf("code = %d", code)
	}
	if v, _ := e.view(t); v.Status != "signedIn" || v.Email != "user@example.test" {
		t.Fatalf("陌生回调把人踢下线了：%+v", v)
	}
}

func TestCallbackRejectsForeignHost(t *testing.T) {
	e := newAcctEnv(t)
	state := e.startLogin(t)
	req, _ := nethttp.NewRequest("GET", e.srv.URL+"/api/v1/account/login/callback?code=c&state="+state, nil)
	req.Host = "evil.example:5123"
	resp, err := e.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || e.cloud.exchanges.Load() != 0 {
		t.Fatalf("code = %d exchanges = %d，DNS 重绑定的 Host 应被拒", resp.StatusCode, e.cloud.exchanges.Load())
	}
}

func TestAccountResponsesNeverContainSecrets(t *testing.T) {
	e := newAcctEnv(t)
	state := e.startLogin(t)
	_, startBody, _ := e.do(t, "POST", "/api/v1/account/login/start", true)
	_, cbBody, _ := e.callback(t, "code="+acctSecretCode+"&state="+state)
	_, pendingOrNot, _ := e.do(t, "GET", "/api/v1/account", true)
	e.login(t)
	v, getBody := e.view(t)
	_, delBody, _ := e.do(t, "DELETE", "/api/v1/account", true)
	if v.Status != "signedIn" || v.Email != "user@example.test" || v.BalanceCredits == nil || *v.BalanceCredits != 1000 || !v.BalanceAvailable {
		t.Fatalf("view = %+v", v)
	}
	for _, body := range []string{startBody, cbBody, pendingOrNot, getBody, delBody} {
		for _, secret := range []string{acctSecretToken, acctSecretCode, "codeVerifier", "accessToken"} {
			if strings.Contains(body, secret) {
				t.Errorf("响应里出现 %q：%s", secret, body)
			}
		}
	}
}

func TestAccountBalanceFetchedLiveAndCloudDownKeepsEmail(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)

	e.cloud.me = func() (*cloud.User, error) {
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 42}, nil
	}
	if v, _ := e.view(t); v.BalanceCredits == nil || *v.BalanceCredits != 42 {
		t.Fatalf("余额应每次现取：%+v", v)
	}

	e.cloud.me = func() (*cloud.User, error) { return nil, errors.New("请求云端失败：connection refused") }
	v, body := e.view(t)
	if v.Status != "signedIn" || v.Email != "user@example.test" || v.BalanceAvailable || v.BalanceCredits != nil {
		t.Fatalf("云端不可达应返回已登录的邮箱和余额暂不可用：%s", body)
	}
}

func TestAccountCloudAuthErrorSignsOut(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)
	e.cloud.me = func() (*cloud.User, error) { return nil, &cloud.APIError{Status: 401, Code: cloud.CodeTokenExpired} }
	v, body := e.view(t)
	if v.Status != "signedOut" || v.Notice == "" || v.Email != "" {
		t.Fatalf("TOKEN_ 错误应转为未登录：%s", body)
	}
	if v2, _ := e.view(t); v2.Status != "signedOut" {
		t.Fatal("转为未登录后应保持")
	}
}

func TestAccountLogout(t *testing.T) {
	e := newAcctEnv(t)
	e.login(t)
	code, body, _ := e.do(t, "DELETE", "/api/v1/account", true)
	if code != 200 || !strings.Contains(body, `"status":"signedOut"`) {
		t.Fatalf("DELETE = %d %s", code, body)
	}
	if v, _ := e.view(t); v.Status != "signedOut" || v.Notice != "" {
		t.Fatalf("view = %+v", v)
	}
	// 已登录时发起登录被拒；退出后可以
	e.login(t)
	if code, body, _ := e.do(t, "POST", "/api/v1/account/login/start", true); code != 409 || !strings.Contains(body, "ALREADY_SIGNED_IN") {
		t.Fatalf("已登录发起登录 = %d %s", code, body)
	}
}
