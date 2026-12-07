package cloud

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testToken = "desk_secret_token_value"

func staticToken(tok string) TokenFunc {
	return func(context.Context) (string, error) { return tok, nil }
}

func newTestClient(t *testing.T, origin string, mutate ...func(*Options)) *Client {
	t.Helper()
	opts := Options{Origin: origin, Token: staticToken(testToken), Timeout: 2 * time.Second, UploadTimeout: 2 * time.Second}
	for _, m := range mutate {
		m(&opts)
	}
	c, err := NewClient(opts)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// call 把每个需要令牌的方法包成同一个签名，方便按方法逐个跑成功、401、余额不足、超时。
type call struct {
	name   string
	method string
	path   string
	ok     string // 成功响应体
	run    func(c *Client) error
}

func calls() []call {
	return []call{
		{"Me", "GET", "/api/v1/desktop/me", `{"id":"1001","email":"a@b.test","balanceCredits":990}`, func(c *Client) error {
			u, err := c.Me(context.Background())
			if err == nil && (u.ID != "1001" || u.Email != "a@b.test" || u.BalanceCredits != 990) {
				return errors.New("Me 解析结果不对")
			}
			return err
		}},
		{"Models", "GET", "/api/v1/desktop/models", `{"data":[{"modelId":"m1","type":"image","name":"图","priceNote":"10 积分","uiSchema":{"ratio":{"options":[]}},"inputLimits":{"image":{"max":4}}}]}`, func(c *Client) error {
			ms, err := c.Models(context.Background())
			if err == nil && (len(ms) != 1 || ms[0].ModelID != "m1" || ms[0].Type != "image" || !strings.Contains(string(ms[0].InputLimits), "max")) {
				return errors.New("Models 解析结果不对")
			}
			return err
		}},
		{"Estimate", "POST", "/api/v1/desktop/models/estimate", `{"modelId":"m1","credits":10}`, func(c *Client) error {
			e, err := c.Estimate(context.Background(), EstimateRequest{ModelID: "m1", Inputs: map[string]any{"ratio": "1:1"}})
			if err == nil && (e.ModelID != "m1" || e.Credits != 10) {
				return errors.New("Estimate 解析结果不对")
			}
			return err
		}},
		{"SubmitGeneration", "POST", "/api/v1/desktop/generations", genJSON("processing"), func(c *Client) error {
			g, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: "k1"})
			if err == nil && (g.ID != "5001" || g.Status != StatusProcessing || g.Terminal() || g.CreditsCharged != 10) {
				return errors.New("SubmitGeneration 解析结果不对")
			}
			return err
		}},
		{"GetGeneration", "GET", "/api/v1/desktop/generations/5001", genJSON("succeeded"), func(c *Client) error {
			g, err := c.GetGeneration(context.Background(), "5001")
			if err == nil && (g.Status != StatusSucceeded || !g.Terminal() || len(g.Outputs) != 1 || g.Outputs[0].URL == "") {
				return errors.New("GetGeneration 解析结果不对")
			}
			return err
		}},
		{"UploadTemp", "POST", "/api/v1/desktop/uploads", `{"url":"https://cdn.test/tmp/up_1.png","expiresAt":"2026-12-07T08:00:00Z","size":5,"contentType":"image/png"}`, func(c *Client) error {
			u, err := c.UploadTemp(context.Background(), "a.png", "image/png", strings.NewReader("hello"))
			if err == nil && (u.URL == "" || u.Size != 5 || u.ExpiresAt.IsZero()) {
				return errors.New("UploadTemp 解析结果不对")
			}
			return err
		}},
	}
}

func genJSON(status string) string {
	out := "[]"
	if status == "succeeded" {
		out = `[{"kind":"image","contentType":"image/png","url":"https://cdn.test/o.png"}]`
	}
	return `{"id":"5001","modelId":"m1","status":"` + status + `","outputs":` + out +
		`,"creditsCharged":10,"error":null,"pollAfterMs":200,"createdAt":"2026-12-06T08:00:00Z","updatedAt":"2026-12-06T08:00:00Z"}`
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

const (
	tokenInvalidBody = `{"error":{"code":"TOKEN_INVALID","message":"令牌无效 ` + testToken + `","retryable":false}}`
	noBalanceBody    = `{"error":{"code":"INSUFFICIENT_BALANCE","message":"可用余额不足 SECRET-MSG","retryable":false}}`
)

func TestEveryMethod(t *testing.T) {
	for _, tc := range calls() {
		t.Run(tc.name+"/成功", func(t *testing.T) {
			var gotAuth, gotMethod, gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth, gotMethod, gotPath = r.Header.Get("Authorization"), r.Method, r.URL.Path
				writeJSON(w, 200, tc.ok)
			}))
			defer srv.Close()
			if err := tc.run(newTestClient(t, srv.URL)); err != nil {
				t.Fatal(err)
			}
			if gotAuth != "Bearer "+testToken {
				t.Errorf("Authorization = %q", gotAuth)
			}
			if gotMethod != tc.method || gotPath != tc.path {
				t.Errorf("请求 = %s %s，期望 %s %s", gotMethod, gotPath, tc.method, tc.path)
			}
		})

		t.Run(tc.name+"/401", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 401, tokenInvalidBody)
			}))
			defer srv.Close()
			err := tc.run(newTestClient(t, srv.URL))
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != 401 || ae.Code != CodeTokenInvalid || ae.Retryable {
				t.Fatalf("err = %v", err)
			}
			if !IsAuthError(err) || IsCode(err, CodeInsufficientBalance) {
				t.Errorf("IsAuthError / IsCode 判断不对：%v", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("错误文本含令牌：%v", err)
			}
		})

		t.Run(tc.name+"/余额不足", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 400, noBalanceBody)
			}))
			defer srv.Close()
			err := tc.run(newTestClient(t, srv.URL))
			if !IsCode(err, CodeInsufficientBalance) {
				t.Fatalf("err = %v", err)
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != 400 || ae.Message != "可用余额不足 SECRET-MSG" || ae.Retryable {
				t.Errorf("APIError = %+v", ae)
			}
			if strings.Contains(err.Error(), "SECRET-MSG") || IsAuthError(err) {
				t.Errorf("Error() 不应带云端 message：%v", err)
			}
		})

		t.Run(tc.name+"/超时", func(t *testing.T) {
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}))
			defer srv.Close()
			defer close(release)
			c := newTestClient(t, srv.URL, func(o *Options) { o.Timeout = 50 * time.Millisecond; o.UploadTimeout = 50 * time.Millisecond })
			start := time.Now()
			err := tc.run(c)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v，期望超时", err)
			}
			if time.Since(start) > time.Second {
				t.Errorf("超时没有及时生效：%v", time.Since(start))
			}
			if strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), srv.URL) {
				t.Errorf("错误文本含令牌或完整地址：%v", err)
			}
		})

		t.Run(tc.name+"/调用方取消", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(holdUntilGone))
			defer srv.Close()
			c := newTestClient(t, srv.URL, func(o *Options) { o.Timeout = 10 * time.Second; o.UploadTimeout = 10 * time.Second })
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(30*time.Millisecond, cancel)
			start := time.Now()
			err := runWithCtx(tc.name, c, ctx)
			if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v，期望 context.Canceled", err)
			}
			if time.Since(start) > time.Second {
				t.Errorf("取消没有及时生效：%v", time.Since(start))
			}
		})
	}
}

// holdUntilGone 先把请求体读完（Go 服务端读完请求体才会监测客户端断开），再等客户端走掉。
func holdUntilGone(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}

// runWithCtx 用调用方给的 ctx 跑指定方法，只看错误。
func runWithCtx(name string, c *Client, ctx context.Context) error {
	var err error
	switch name {
	case "Me":
		_, err = c.Me(ctx)
	case "Models":
		_, err = c.Models(ctx)
	case "Estimate":
		_, err = c.Estimate(ctx, EstimateRequest{ModelID: "m1"})
	case "SubmitGeneration":
		_, err = c.SubmitGeneration(ctx, SubmitRequest{ModelID: "m1", IdempotencyKey: "k"})
	case "GetGeneration":
		_, err = c.GetGeneration(ctx, "5001")
	case "UploadTemp":
		_, err = c.UploadTemp(ctx, "a.bin", "", strings.NewReader("x"))
	}
	return err
}

func TestAuthErrorCodes(t *testing.T) {
	for code, auth := range map[string]bool{
		CodeTokenInvalid: true, CodeTokenExpired: true, CodeTokenRevoked: true,
		CodeAudienceDenied: false, CodeInsufficientBalance: false, CodeModelNotFound: false,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 401, `{"error":{"code":"`+code+`","message":"m","retryable":false}}`)
		}))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		if IsAuthError(err) != auth || !IsCode(err, code) {
			t.Errorf("%s：IsAuthError=%v，期望 %v", code, IsAuthError(err), auth)
		}
	}
	if IsAuthError(nil) || IsAuthError(errors.New("x")) {
		t.Error("非 APIError 不是 auth 错误")
	}
}

func TestNotConfigured(t *testing.T) {
	t.Setenv(OriginEnv, "")
	if OriginFromEnv() != "" {
		t.Fatal("环境变量未设时应返回空串")
	}
	c := newTestClient(t, OriginFromEnv())
	if c.Configured() {
		t.Fatal("没有地址时 Configured 应为 false")
	}
	for _, tc := range calls() {
		if err := tc.run(c); !errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s：err = %v，期望 ErrNotConfigured", tc.name, err)
		}
	}
	if _, _, err := c.ChatBaseURL(context.Background()); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("ChatBaseURL：err = %v", err)
	}
	if _, err := c.Exchange(context.Background(), validExchange()); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("Exchange：err = %v", err)
	}
	if _, err := c.LoginURL("http://127.0.0.1:1/cb", "s", "c"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("LoginURL：err = %v", err)
	}
	if !strings.Contains(ErrNotConfigured.Error(), "未配置云端") || !strings.Contains(ErrNotConfigured.Error(), OriginEnv) {
		t.Errorf("提示文字不明确：%v", ErrNotConfigured)
	}
}

func TestOriginFromEnv(t *testing.T) {
	t.Setenv(OriginEnv, " http://127.0.0.1:9999/ ")
	if got := OriginFromEnv(); got != "http://127.0.0.1:9999/" {
		t.Errorf("OriginFromEnv = %q", got)
	}
	c := newTestClient(t, OriginFromEnv())
	_, tok, err := c.ChatBaseURL(context.Background())
	if err != nil || tok != testToken {
		t.Errorf("ChatBaseURL err=%v tok=%q", err, tok)
	}
}

func TestNewClientRejectsBadOrigin(t *testing.T) {
	bad := []string{
		"not a url", "ftp://host", "http://", "host:80", "http://:80",
		"https://host/some/path", "https://host/prefix/", "https://host?x=1",
		"https://host?", "https://host/?", "https://host#frag", "https://host#", "https://host/#",
		"https://user:pw@host", "https://user@host/", "https://:pw@host",
	}
	for _, o := range bad {
		if _, err := NewClient(Options{Origin: o}); err == nil {
			t.Errorf("%q 应被拒绝", o)
		}
	}
	for _, o := range []string{"https://host.example", "https://host.example/", "http://127.0.0.1:8080", "http://[::1]:8080/", "  https://host.example  "} {
		if _, err := NewClient(Options{Origin: o}); err != nil {
			t.Errorf("%q 应通过：%v", o, err)
		}
	}
}

func TestOriginTrailingSlashRequestPath(t *testing.T) {
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uris = append(uris, r.RequestURI)
		writeJSON(w, 200, `{"id":"1","email":"e","balanceCredits":1}`)
	}))
	defer srv.Close()
	for _, suffix := range []string{"", "/", "//"} {
		if _, err := newTestClient(t, srv.URL+suffix).Me(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for _, u := range uris {
		if u != "/api/v1/desktop/me" {
			t.Errorf("请求 URI = %q，应恰好是 /api/v1/desktop/me", u)
		}
	}
	if len(uris) != 3 {
		t.Errorf("请求数 = %d", len(uris))
	}
	// 带路径的 Origin 在构造时就被拒绝，不会悄悄打到错误的路径
	var hits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv2.Close()
	if _, err := NewClient(Options{Origin: srv2.URL + "/prefix"}); err == nil {
		t.Error("带路径的 Origin 应被拒绝")
	}
	if hits.Load() != 0 {
		t.Error("不应发请求")
	}
}

func TestChatBaseURL(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:8080/")
	base, tok, err := c.ChatBaseURL(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if base != "http://127.0.0.1:8080/api/v1/desktop/v1" || tok != testToken {
		t.Errorf("base=%q tok=%q", base, tok)
	}
	c = newTestClient(t, "http://127.0.0.1:8080", func(o *Options) { o.Token = nil })
	if _, _, err := c.ChatBaseURL(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Errorf("无令牌回调：err = %v", err)
	}
}

func TestChatBaseURLTokenBoundByTimeout(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:8080", func(o *Options) {
		o.Timeout = 20 * time.Millisecond
		o.Token = func(ctx context.Context) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
				return testToken, nil
			}
		}
	})
	start := time.Now()
	_, _, err := c.ChatBaseURL(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("err=%v 耗时=%v", err, time.Since(start))
	}
}

func TestNoTokenSendsNothing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); writeJSON(w, 200, "{}") }))
	defer srv.Close()
	for name, tf := range map[string]TokenFunc{
		"nil":  nil,
		"空串":   staticToken(""),
		"回调出错": func(context.Context) (string, error) { return "", errors.New("keychain 不可用") },
	} {
		c := newTestClient(t, srv.URL, func(o *Options) { o.Token = tf })
		if _, err := c.Me(context.Background()); err == nil {
			t.Errorf("%s：应报错", name)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("没有令牌时不应发请求，实际 %d 次", hits.Load())
	}
}

func TestTokenFetchedPerRequest(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization"))
		mu.Unlock()
		writeJSON(w, 200, `{"id":"1","email":"e","balanceCredits":1}`)
	}))
	defer srv.Close()
	n := 0
	c := newTestClient(t, srv.URL, func(o *Options) {
		o.Token = func(context.Context) (string, error) { n++; return fmt.Sprintf("tok%d", n), nil }
	})
	for i := 0; i < 2; i++ {
		if _, err := c.Me(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0] != "Bearer tok1" || seen[1] != "Bearer tok2" {
		t.Errorf("令牌应每次现取：%v", seen)
	}
}

func TestTokenCallbackBoundByTimeout(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, 200, `{"id":"1","email":"e","balanceCredits":1}`)
	}))
	defer srv.Close()
	cases := map[string]TokenFunc{
		"回调等 ctx": func(ctx context.Context) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
				return testToken, nil
			}
		},
		"回调不理 ctx，超时后才返回": func(context.Context) (string, error) {
			time.Sleep(150 * time.Millisecond)
			return testToken, nil
		},
	}
	for name, tf := range cases {
		c := newTestClient(t, srv.URL, func(o *Options) { o.Timeout = 30 * time.Millisecond; o.Token = tf })
		start := time.Now()
		_, err := c.Me(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s：取令牌应受总时限约束：err=%v", name, err)
		}
		if el := time.Since(start); el > time.Second {
			t.Errorf("%s：耗时 %v", name, el)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("超时后不应发请求，实际 %d 次", hits.Load())
	}
}

func TestTokenCallbackCancelledByCaller(t *testing.T) {
	c := newTestClient(t, "http://127.0.0.1:1", func(o *Options) {
		o.Token = func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }
	})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := c.Me(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestSubmitGenerationRequest(t *testing.T) {
	var mu sync.Mutex
	var keys []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		bodies = append(bodies, string(b))
		mu.Unlock()
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
		}
		writeJSON(w, 200, genJSON("processing"))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	req := SubmitRequest{ModelID: "m1", Inputs: map[string]any{"prompt": "猫"}, IdempotencyKey: "idem-1"}
	g1, err1 := c.SubmitGeneration(context.Background(), req)
	g2, err2 := c.SubmitGeneration(context.Background(), req)
	if err1 != nil || err2 != nil || g1.ID != g2.ID {
		t.Fatalf("g1=%+v g2=%+v err=%v %v", g1, g2, err1, err2)
	}
	if len(keys) != 2 || keys[0] != "idem-1" || keys[1] != "idem-1" {
		t.Errorf("两次请求实际发出的幂等键应相同且是 idem-1：%v", keys)
	}
	for _, b := range bodies {
		var m map[string]any
		if err := json.Unmarshal([]byte(b), &m); err != nil {
			t.Fatal(err)
		}
		if m["modelId"] != "m1" || m["inputs"] == nil || m["idempotencyKey"] != nil || m["params"] != nil || len(m) != 2 {
			t.Errorf("请求体应只有 modelId 和 inputs：%s", b)
		}
	}
	if _, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1"}); err == nil {
		t.Error("没有幂等键应拒绝")
	}
	if len(keys) != 2 {
		t.Error("没有幂等键时不应发请求")
	}
}

// 换键就是新请求：客户端不会替调用方改键。
func TestSubmitDifferentKeysAreDifferentHeaders(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		writeJSON(w, 200, genJSON("processing"))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	for _, k := range []string{"a", "b"} {
		if _, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: k}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(keys, ",") != "a,b" {
		t.Errorf("keys = %v", keys)
	}
}

func TestIdempotencyErrors(t *testing.T) {
	cases := []struct {
		code  string
		retry bool
	}{
		{CodeIdempotencyKeyReused, false},
		{CodeIdempotencyInProgress, true},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 409, fmt.Sprintf(`{"error":{"code":%q,"message":"m","retryable":%v}}`, tc.code, tc.retry))
		}))
		_, err := newTestClient(t, srv.URL).SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: "k"})
		srv.Close()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != tc.code || ae.Status != 409 || ae.Retryable != tc.retry || IsRetryable(err) != tc.retry {
			t.Errorf("%s：err = %v", tc.code, err)
		}
	}
}

func TestNoAutomaticRetry(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, 502, `{"error":{"code":"UPSTREAM_FAILED","message":"上游出错","retryable":true}}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: "k"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != CodeUpstreamFailed || !ae.Retryable || hits.Load() != 1 {
		t.Fatalf("err=%v hits=%d", err, hits.Load())
	}
}

func TestErrorBodyExtraFieldsIgnoredAndRequestID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, `{"error":{"code":"MODEL_NOT_FOUND","message":"m","retryable":false,"requestId":"req_1","details":{"x":[1,2]},"future":true},"extra":1}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Estimate(context.Background(), EstimateRequest{ModelID: "x"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != CodeModelNotFound || ae.RequestID != "req_1" || ae.Status != 404 {
		t.Fatalf("err = %v", err)
	}
}

func TestUnknownCodeKeepsCloudClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 418, `{"error":{"code":"BRAND_NEW_CODE","message":"m","retryable":true}}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Me(context.Background())
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "BRAND_NEW_CODE" || ae.Status != 418 || !ae.Retryable {
		t.Fatalf("err = %v", err)
	}
}

func TestNonStandardErrorBody(t *testing.T) {
	cases := []struct {
		status int
		body   string
		code   string
		retry  bool
	}{
		{502, "<html>Bad Gateway SECRET-PAGE</html>", CodeUpstreamFailed, true},
		{500, "boom SECRET-PAGE", CodeUpstreamFailed, true},
		{503, "unavailable SECRET-PAGE", CodeUpstreamUnavailable, true},
		{504, "timeout SECRET-PAGE", CodeUpstreamUnavailable, true},
		{429, "slow down SECRET-PAGE", CodeRateLimited, true},
		{401, "nope SECRET-PAGE", CodeTokenInvalid, false},
		{400, "bad SECRET-PAGE", CodeInvalidRequest, false},
		{413, "big SECRET-PAGE", CodeFileTooLarge, false},
		{402, "pay SECRET-PAGE", CodeUnknownError, false},
		{403, "no SECRET-PAGE", CodeUnknownError, false},
		{404, "", CodeUnknownError, false},
		{402, `{"error":"积分不足 SECRET-PAGE"}`, CodeUnknownError, false}, // 云端现有接口的字符串 error 外壳
		{400, `{"error":{"message":"没有 code SECRET-PAGE"}}`, CodeInvalidRequest, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.status, tc.body) }))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != tc.code || ae.Retryable != tc.retry || ae.Status != tc.status {
			t.Errorf("status %d：err = %v，期望 %s retryable=%v", tc.status, err, tc.code, tc.retry)
			continue
		}
		if strings.Contains(err.Error(), "SECRET-PAGE") || strings.Contains(ae.Message, "SECRET-PAGE") {
			t.Errorf("不应回显非标准响应内容：%v / %q", err, ae.Message)
		}
	}
}

func TestErrorTextOmitsCloudMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 401, tokenInvalidBody) }))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Me(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "令牌无效") {
		t.Fatalf("Error() 不应带出云端 message：%v", err)
	}
	if err.Error() != "云端错误 TOKEN_INVALID（HTTP 401）" {
		t.Errorf("Error() = %q", err.Error())
	}
	var ae *APIError
	if !errors.As(err, &ae) || !strings.Contains(ae.Message, testToken) {
		t.Errorf("Message 字段仍应保留给调用方：%+v", ae)
	}
}

func TestBadSuccessBody(t *testing.T) {
	for name, body := range map[string]string{"不是 JSON": "not json", "被截断": `{"id":"1","email":`, "空": ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, body) }))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		var ae *APIError
		var se *json.SyntaxError
		if err == nil || errors.As(err, &ae) || !strings.Contains(err.Error(), "云端响应不是预期的 JSON") {
			t.Errorf("%s：err = %v，期望「云端响应不是预期的 JSON」", name, err)
		}
		if name != "空" && !errors.As(err, &se) {
			t.Errorf("%s：应能取到 *json.SyntaxError：%v", name, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, `{"id":123,"email":"e","balanceCredits":1}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Me(context.Background())
	var ute *json.UnmarshalTypeError
	if !errors.As(err, &ute) {
		t.Errorf("ID 必须是字符串，数字应报类型错误：%v", err)
	}
}

func TestNoRedirectFollow(t *testing.T) {
	var otherHit atomic.Bool
	var otherAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHit.Store(true)
		otherAuth.Store(r.Header.Get("Authorization"))
		writeJSON(w, 200, `{"id":"1","email":"e","balanceCredits":1}`)
	}))
	defer other.Close()
	for _, status := range []int{301, 302, 303, 307, 308} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/steal?x=SECRET-LOC", status)
		}))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		if !errors.Is(err, ErrUnexpectedRedirect) {
			t.Errorf("%d：err = %v，期望 ErrUnexpectedRedirect", status, err)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET-LOC") {
			t.Errorf("错误文本不应含 Location：%v", err)
		}
	}
	if otherHit.Load() {
		t.Errorf("不应跟随重定向，另一个端口收到了 Authorization=%v", otherAuth.Load())
	}
	// 调用方自己传进来的 http.Client 不被改动
	own := &http.Client{}
	if _, err := NewClient(Options{Origin: other.URL, HTTPClient: own}); err != nil || own.CheckRedirect != nil {
		t.Errorf("不应修改调用方的 http.Client：%v", err)
	}
}

func TestUploadTempMultipart(t *testing.T) {
	var filename, ctype, content, expect string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expect = r.Header.Get("Expect")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("multipart 解析失败：%v", err)
			return
		}
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Errorf("没有 file 字段：%v", err)
			return
		}
		b, _ := io.ReadAll(f)
		filename, ctype, content = h.Filename, h.Header.Get("Content-Type"), string(b)
		writeJSON(w, 200, `{"url":"https://cdn.test/u","expiresAt":"2026-12-07T08:00:00Z","size":11,"contentType":"image/png"}`)
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv.URL).UploadTemp(context.Background(), `a"b.png`, "image/png", strings.NewReader("hello-bytes")); err != nil {
		t.Fatal(err)
	}
	if filename != `a"b.png` || ctype != "image/png" || content != "hello-bytes" {
		t.Errorf("filename=%q ctype=%q content=%q", filename, ctype, content)
	}
	if expect != "100-continue" {
		t.Errorf("上传应带 Expect: 100-continue，实际 %q", expect)
	}
}

func TestUploadTempTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 413, `{"error":{"code":"FILE_TOO_LARGE","message":"文件超过 20 MiB 上限","retryable":false}}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).UploadTemp(context.Background(), "big.bin", "", strings.NewReader("x"))
	if !IsCode(err, CodeFileTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

type zeroReader struct{ n int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.n {
		p = p[:z.n]
	}
	clear(p)
	z.n -= int64(len(p))
	return len(p), nil
}

// 云端读到请求头就判定超限，回 413 后立刻断开：客户端要看到 FILE_TOO_LARGE，而不是 broken pipe。
func TestUploadTempEarly413NoBrokenPipe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var bodyBytes atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.Header.Get("Expect") != "100-continue" {
					bodyBytes.Add(1 << 30) // 没带 Expect，客户端会把请求体直接写过来，让测试失败
				}
				body := `{"error":{"code":"FILE_TOO_LARGE","message":"x","retryable":false}}`
				_, _ = fmt.Fprintf(c, "HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			}()
		}
	}()
	for i := 0; i < 30; i++ {
		_, err := newTestClient(t, "http://"+ln.Addr().String()).UploadTemp(context.Background(), "big", "", &zeroReader{60 << 20})
		if !IsCode(err, CodeFileTooLarge) {
			t.Fatalf("第 %d 次：err = %v，期望 FILE_TOO_LARGE", i, err)
		}
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status != 413 {
			t.Fatalf("第 %d 次：%+v", i, ae)
		}
	}
	if bodyBytes.Load() != 0 {
		t.Errorf("云端没回 100 就给了 413，客户端不应再发请求体")
	}
}

func TestUploadTempReaderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeJSON(w, 200, "{}")
	}))
	defer srv.Close()
	boom := errors.New("磁盘读失败")
	_, err := newTestClient(t, srv.URL).UploadTemp(context.Background(), "a.bin", "", io.MultiReader(strings.NewReader("ab"), errReader{boom}))
	if !errors.Is(err, boom) {
		t.Fatalf("读文件失败应原样报出：err = %v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func validExchange() ExchangeRequest {
	return ExchangeRequest{Code: "code_1", State: "st_1", RedirectURI: "http://127.0.0.1:53124/callback", CodeVerifier: "verifier-1"}
}

const exchangeOK = `{"accessToken":"desk_abc","tokenType":"Bearer","expiresAt":"2026-12-07T08:00:00Z","state":"st_1","user":{"id":"1001","email":"a@b.test","balanceCredits":1000}}`

func TestExchange(t *testing.T) {
	t.Run("成功，且不需要令牌", func(t *testing.T) {
		var gotAuth, gotMethod, gotPath, gotBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotAuth, gotMethod, gotPath, gotBody = r.Header.Get("Authorization"), r.Method, r.URL.Path, string(b)
			writeJSON(w, 200, exchangeOK)
		}))
		defer srv.Close()
		tokenCalls := 0
		c := newTestClient(t, srv.URL, func(o *Options) {
			o.Token = func(context.Context) (string, error) { tokenCalls++; return testToken, nil }
		})
		s, err := c.Exchange(context.Background(), validExchange())
		if err != nil {
			t.Fatal(err)
		}
		if gotAuth != "" || tokenCalls != 0 {
			t.Errorf("exchange 不带令牌：Authorization=%q 回调次数=%d", gotAuth, tokenCalls)
		}
		if gotMethod != "POST" || gotPath != "/api/v1/desktop/auth/exchange" {
			t.Errorf("请求 = %s %s", gotMethod, gotPath)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(gotBody), &m); err != nil || m["code"] != "code_1" || m["state"] != "st_1" || m["redirectUri"] != "http://127.0.0.1:53124/callback" || m["codeVerifier"] != "verifier-1" || len(m) != 4 {
			t.Errorf("请求体 = %s", gotBody)
		}
		if s.AccessToken != "desk_abc" || s.TokenType != "Bearer" || s.State != "st_1" || s.User.ID != "1001" || s.User.BalanceCredits != 1000 || !s.ExpiresAt.Equal(time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)) {
			t.Errorf("Session = %+v", s)
		}
		for _, str := range []string{s.String(), fmt.Sprintf("%v", s), fmt.Sprintf("%+v", *s)} {
			if strings.Contains(str, "desk_abc") {
				t.Errorf("Session 的字符串形式不应含令牌：%s", str)
			}
		}
	})

	t.Run("不配 Token 回调也能换", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, exchangeOK) }))
		defer srv.Close()
		if _, err := newTestClient(t, srv.URL, func(o *Options) { o.Token = nil }).Exchange(context.Background(), validExchange()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("CODE_INVALID", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 400, `{"error":{"code":"CODE_INVALID","message":"授权码无效","retryable":false}}`)
		}))
		defer srv.Close()
		_, err := newTestClient(t, srv.URL).Exchange(context.Background(), validExchange())
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != CodeCodeInvalid || ae.Status != 400 || ae.Retryable || IsAuthError(err) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("超时", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)
		c := newTestClient(t, srv.URL, func(o *Options) { o.Timeout = 50 * time.Millisecond })
		start := time.Now()
		_, err := c.Exchange(context.Background(), validExchange())
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
			t.Fatalf("err=%v 耗时=%v", err, time.Since(start))
		}
	})

	t.Run("调用方取消", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(holdUntilGone))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancel)
		if _, err := newTestClient(t, srv.URL).Exchange(ctx, validExchange()); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("state 不一致不采用令牌", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, strings.Replace(exchangeOK, `"state":"st_1"`, `"state":"st_other"`, 1))
		}))
		defer srv.Close()
		s, err := newTestClient(t, srv.URL).Exchange(context.Background(), validExchange())
		if !errors.Is(err, ErrStateMismatch) || s != nil {
			t.Fatalf("s=%v err=%v", s, err)
		}
	})

	t.Run("响应缺 accessToken", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, `{"state":"st_1","user":{"id":"1","email":"e","balanceCredits":1}}`)
		}))
		defer srv.Close()
		if _, err := newTestClient(t, srv.URL).Exchange(context.Background(), validExchange()); err == nil {
			t.Fatal("应报错")
		}
	})

	t.Run("缺字段不发请求", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		defer srv.Close()
		c := newTestClient(t, srv.URL)
		for _, mut := range []func(*ExchangeRequest){
			func(r *ExchangeRequest) { r.Code = "" }, func(r *ExchangeRequest) { r.State = "" },
			func(r *ExchangeRequest) { r.RedirectURI = "" }, func(r *ExchangeRequest) { r.CodeVerifier = "" },
		} {
			req := validExchange()
			mut(&req)
			if _, err := c.Exchange(context.Background(), req); err == nil {
				t.Error("缺字段应报错")
			}
		}
		if hits.Load() != 0 {
			t.Errorf("缺字段时不应发请求，实际 %d 次", hits.Load())
		}
	})
}

func TestLoginURL(t *testing.T) {
	c := newTestClient(t, "https://cloud.example/")
	raw, err := c.LoginURL("http://127.0.0.1:53124/callback", "st_1&x=y", CodeChallenge("verifier"))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "https" || u.Host != "cloud.example" || u.Path != "/api/v1/desktop/auth/login" || u.Fragment != "" {
		t.Errorf("url = %s", raw)
	}
	q := u.Query()
	want := map[string]string{
		"redirect_uri": "http://127.0.0.1:53124/callback", "state": "st_1&x=y",
		"code_challenge": CodeChallenge("verifier"), "code_challenge_method": "S256",
	}
	if len(q) != len(want) {
		t.Errorf("query = %v", q)
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q，期望 %q", k, q.Get(k), v)
		}
	}
	if strings.Contains(raw, "token") || strings.Contains(raw, testToken) {
		t.Errorf("登录地址里不应有令牌：%s", raw)
	}
	for _, args := range [][3]string{{"", "s", "c"}, {"http://127.0.0.1:1/cb", "", "c"}, {"http://127.0.0.1:1/cb", "s", ""}} {
		if _, err := c.LoginURL(args[0], args[1], args[2]); err == nil {
			t.Errorf("%v 应报错", args)
		}
	}
}

func TestCodeChallengeRFC7636Vector(t *testing.T) {
	got := CodeChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk")
	if got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Errorf("CodeChallenge = %s", got)
	}
}

func TestGenerationDecode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, `{"id":"9007199254740993","modelId":"m","status":"failed","outputs":[],"creditsCharged":0,"error":{"code":"UPSTREAM_FAILED","message":"m","retryable":true},"pollAfterMs":0,"createdAt":"2026-12-06T08:00:00Z","updatedAt":"2026-12-06T08:00:03+08:00"}`)
	}))
	defer srv.Close()
	g, err := newTestClient(t, srv.URL).GetGeneration(context.Background(), "9007199254740993")
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != "9007199254740993" || !g.Terminal() || g.Error == nil || g.Error.Code != CodeUpstreamFailed || !g.Error.Retryable || g.CreditsCharged != 0 {
		t.Errorf("g = %+v", g)
	}
	if _, err := newTestClient(t, srv.URL).GetGeneration(context.Background(), ""); err == nil {
		t.Error("空 ID 应报错")
	}
}

func TestGetGenerationEscapesID(t *testing.T) {
	var uri string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uri = r.RequestURI
		writeJSON(w, 200, genJSON("processing"))
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv.URL).GetGeneration(context.Background(), "a/b?c"); err != nil {
		t.Fatal(err)
	}
	if uri != "/api/v1/desktop/generations/a%2Fb%3Fc" {
		t.Errorf("uri = %s", uri)
	}
}

func TestGenerationPollAfter(t *testing.T) {
	g := &Generation{Status: StatusProcessing, PollAfterMs: 250}
	if g.PollAfter(time.Second) != 250*time.Millisecond {
		t.Error("应取云端给的间隔")
	}
	if (&Generation{}).PollAfter(time.Second) != time.Second {
		t.Error("云端没给时应取默认值")
	}
}
