package cloud

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

// call 把每个方法包成同一个签名，方便按方法逐个跑成功、401、余额不足、超时。
type call struct {
	name   string
	method string
	path   string
	ok     string // 成功响应体
	run    func(c *Client) error
}

func calls() []call {
	return []call{
		{"Me", "GET", "/api/v1/desktop/me", `{"id":"u_1","email":"a@b.test","credits":990}`, func(c *Client) error {
			u, err := c.Me(context.Background())
			if err == nil && (u.ID != "u_1" || u.Email != "a@b.test" || u.Credits != 990) {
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
			e, err := c.Estimate(context.Background(), EstimateRequest{ModelID: "m1", Params: map[string]any{"ratio": "1:1"}})
			if err == nil && (e.ModelID != "m1" || e.Credits != 10) {
				return errors.New("Estimate 解析结果不对")
			}
			return err
		}},
		{"SubmitGeneration", "POST", "/api/v1/desktop/generations", genJSON("processing"), func(c *Client) error {
			g, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: "k1"})
			if err == nil && (g.ID != "gen_1" || g.Status != StatusProcessing || g.Terminal() || g.CreditsCharged != 10) {
				return errors.New("SubmitGeneration 解析结果不对")
			}
			return err
		}},
		{"GetGeneration", "GET", "/api/v1/desktop/generations/gen_1", genJSON("succeeded"), func(c *Client) error {
			g, err := c.GetGeneration(context.Background(), "gen_1")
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
	return `{"id":"gen_1","modelId":"m1","status":"` + status + `","outputs":` + out +
		`,"creditsCharged":10,"error":null,"pollAfterMs":200,"createdAt":"2026-12-06T08:00:00Z","updatedAt":"2026-12-06T08:00:00Z"}`
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

const (
	tokenInvalidBody = `{"error":{"code":"TOKEN_INVALID","message":"令牌无效","retryable":false}}`
	noCreditsBody    = `{"error":{"code":"INSUFFICIENT_CREDITS","message":"积分不足","retryable":false}}`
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
			if !IsAuthError(err) || IsCode(err, CodeInsufficientCredits) {
				t.Errorf("IsAuthError / IsCode 判断不对：%v", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Errorf("错误文本含令牌：%v", err)
			}
		})

		t.Run(tc.name+"/余额不足", func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 402, noCreditsBody)
			}))
			defer srv.Close()
			err := tc.run(newTestClient(t, srv.URL))
			if !IsCode(err, CodeInsufficientCredits) {
				t.Fatalf("err = %v", err)
			}
			var ae *APIError
			if !errors.As(err, &ae) || ae.Status != 402 || ae.Message != "积分不足" {
				t.Errorf("APIError = %+v", ae)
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
	for _, bad := range []string{"not a url", "ftp://host", "http://", "https://host/some/path", "https://host?x=1", "host:80"} {
		if _, err := NewClient(Options{Origin: bad}); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
	if _, err := NewClient(Options{Origin: "https://host.example/"}); err != nil {
		t.Errorf("带尾斜杠的地址应通过：%v", err)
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

func TestNoTokenSendsNothing(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; writeJSON(w, 200, "{}") }))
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
	if hits != 0 {
		t.Errorf("没有令牌时不应发请求，实际 %d 次", hits)
	}
}

func TestTokenFetchedPerRequest(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		writeJSON(w, 200, `{"id":"u","email":"e","credits":1}`)
	}))
	defer srv.Close()
	n := 0
	c := newTestClient(t, srv.URL, func(o *Options) {
		o.Token = func(context.Context) (string, error) { n++; return "tok" + string(rune('0'+n)), nil }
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

func TestSubmitGenerationBody(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("Content-Type = %q", r.Header.Get("Content-Type"))
		}
		writeJSON(w, 200, genJSON("processing"))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	if _, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", Params: map[string]any{"prompt": "猫"}, IdempotencyKey: "idem-1"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"modelId":"m1"`, `"idempotencyKey":"idem-1"`, `"prompt":"猫"`} {
		if !strings.Contains(body, want) {
			t.Errorf("请求体缺 %s：%s", want, body)
		}
	}
	if _, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1"}); err == nil {
		t.Error("没有幂等键应拒绝")
	}
}

// 同一个幂等键重复提交，云端返回同一个任务；客户端不改写它，也不在内部重试。
func TestSubmitIdempotentReplayIsSameTask(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits > 1 {
			w.Header().Set("Idempotent-Replayed", "true")
		}
		writeJSON(w, 200, genJSON("processing"))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	req := SubmitRequest{ModelID: "m1", IdempotencyKey: "idem-1"}
	g1, err1 := c.SubmitGeneration(context.Background(), req)
	g2, err2 := c.SubmitGeneration(context.Background(), req)
	if err1 != nil || err2 != nil || g1.ID != g2.ID || g1.CreditsCharged != g2.CreditsCharged {
		t.Fatalf("g1=%+v g2=%+v err=%v %v", g1, g2, err1, err2)
	}
	if hits != 2 {
		t.Errorf("每次调用恰好一个请求，实际共 %d 个", hits)
	}
}

func TestNoAutomaticRetry(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		writeJSON(w, 502, `{"error":{"code":"UPSTREAM_FAILED","message":"上游出错","retryable":true}}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", IdempotencyKey: "k"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != CodeUpstreamFailed || !ae.Retryable || hits != 1 {
		t.Fatalf("err=%v hits=%d", err, hits)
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
		{401, "nope", CodeTokenInvalid, false},
		{404, "", CodeInvalidRequest, false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.status, tc.body) }))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != tc.code || ae.Retryable != tc.retry || ae.Status != tc.status {
			t.Errorf("status %d：err = %v", tc.status, err)
		}
		if strings.Contains(err.Error(), "SECRET-PAGE") {
			t.Errorf("不应回显非标准响应内容：%v", err)
		}
	}
}

func TestBadSuccessBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, "not json") }))
	defer srv.Close()
	if _, err := newTestClient(t, srv.URL).Me(context.Background()); err == nil {
		t.Fatal("应报错")
	}
}

func TestUploadTempMultipart(t *testing.T) {
	var filename, ctype, content string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

func TestUploadTempReaderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		writeJSON(w, 200, "{}")
	}))
	defer srv.Close()
	boom := errors.New("磁盘读失败")
	_, err := newTestClient(t, srv.URL).UploadTemp(context.Background(), "a.bin", "", io.MultiReader(strings.NewReader("ab"), errReader{boom}))
	if err == nil {
		t.Fatal("读文件失败应报错")
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestGenerationPollAfter(t *testing.T) {
	g := &Generation{Status: StatusProcessing, PollAfterMs: 250}
	if g.PollAfter(time.Second) != 250*time.Millisecond {
		t.Error("应取云端给的间隔")
	}
	if (&Generation{}).PollAfter(time.Second) != time.Second {
		t.Error("云端没给时应取默认值")
	}
}
